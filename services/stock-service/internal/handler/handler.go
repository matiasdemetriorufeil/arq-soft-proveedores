// Package handler es la capa de entrada HTTP de stock-service: valida la
// request, llama a la capa de servicio y traduce sus errores de negocio a
// problem+json. No tiene reglas propias ni conoce la base de datos.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/stock-service/internal/fav"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/stock-service/internal/repository"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/stock-service/internal/service"
)

// maxCuerpo corta los cuerpos desmedidos antes de decodificarlos: el de una
// reserva son dos campos.
const maxCuerpo = 4 << 10 // 4 KiB

// ServicioStock es lo que el adaptador necesita de la capa de negocio. Está
// declarada acá para poder probar la traducción de errores con un doble, sin
// base de datos.
type ServicioStock interface {
	Reservar(ctx context.Context, sku string, cantidad int, clave string) (repository.Reserva, bool, error)
	Stock(ctx context.Context, sku string) (repository.Stock, error)
	CrearStock(ctx context.Context, sku string, disponible, minimo int) (repository.Stock, error)
	ModificarStock(ctx context.Context, sku string, disponible, minimo int) (repository.Stock, error)
	EliminarStock(ctx context.Context, sku string) error
}

// ServicioOrdenes es lo que el adaptador necesita de la capa de negocio para
// las órdenes de reposición (HU-14). Está declarada acá, igual que
// ServicioStock, para probar la traducción de errores con un doble.
type ServicioOrdenes interface {
	Ordenes(ctx context.Context, estado string) ([]repository.Orden, error)
	TransicionarOrden(ctx context.Context, id, hacia string) (repository.Orden, error)
}

// ServicioPedidos es lo que el adaptador necesita para los pedidos a FAV y su
// webhook (ADR-009).
type ServicioPedidos interface {
	EnviarOrden(ctx context.Context, id string) (repository.Orden, error)
	RecibirAviso(ctx context.Context, a fav.Aviso, alTerminar func(error)) (bool, error)
}

// Salud es el chequeo de /readyz.
type Salud interface {
	Ping(ctx context.Context) error
}

// Config agrupa las dependencias del adaptador HTTP.
type Config struct {
	Servicio ServicioStock
	// Ordenes puede ser nil: en ese caso las rutas de órdenes no se registran
	// y el servicio expone solo la reserva.
	Ordenes ServicioOrdenes
	// Pedidos puede ser nil: sin FAV configurado no hay envío ni webhook.
	Pedidos ServicioPedidos
	// SecretoAvisos verifica la firma del webhook de FAV. Sin él, la ruta del
	// webhook no se registra: un receptor que no puede verificar no tiene que
	// aceptar nada.
	SecretoAvisos string
	Salud         Salud
	APIKeys       []string
	Logger        *slog.Logger
}

// NuevoHandler arma el router con sus middlewares. Las rutas de negocio van
// detrás de conAPIKey; las de salud, no: las consulta el healthcheck del
// contenedor, que no tiene la clave.
func NuevoHandler(cfg Config) http.Handler {
	h := &handler{svc: cfg.Servicio, ordenesSvc: cfg.Ordenes, pedidosSvc: cfg.Pedidos,
		secreto: cfg.SecretoAvisos, salud: cfg.Salud, ahora: time.Now}

	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/stock/reservas",
		conAPIKey(cfg.APIKeys, http.HandlerFunc(h.reservar)))
	// ABM de stock (HU-16). Las rutas cuelgan de /stock/productos y no de
	// /stock/{sku} porque el gateway reenvía el prefijo /api/v1/stock/ completo:
	// un POST a /api/v1/stock, sin barra, quedaría afuera.
	mux.Handle("POST /api/v1/stock/productos",
		conAPIKey(cfg.APIKeys, http.HandlerFunc(h.crearStock)))
	mux.Handle("PUT /api/v1/stock/productos/{sku}",
		conAPIKey(cfg.APIKeys, http.HandlerFunc(h.modificarStock)))
	mux.Handle("DELETE /api/v1/stock/productos/{sku}",
		conAPIKey(cfg.APIKeys, http.HandlerFunc(h.eliminarStock)))
	if cfg.Ordenes != nil {
		// Van antes de GET /api/v1/stock/{sku} en este archivo por claridad;
		// el mux de Go 1.22 elige igual el patrón más específico, así que
		// "ordenes" no se confunde con un SKU.
		mux.Handle("GET /api/v1/stock/ordenes",
			conAPIKey(cfg.APIKeys, http.HandlerFunc(h.ordenes)))
		mux.Handle("POST /api/v1/stock/ordenes/{id}/transiciones",
			conAPIKey(cfg.APIKeys, http.HandlerFunc(h.transicionarOrden)))
	}
	if cfg.Ordenes != nil && cfg.Pedidos != nil {
		mux.Handle("POST /api/v1/stock/ordenes/{id}/pedido",
			conAPIKey(cfg.APIKeys, http.HandlerFunc(h.enviarPedido)))
	}
	if cfg.Pedidos != nil && cfg.SecretoAvisos != "" {
		// Sin API key: lo llama FAV, directo y no por el gateway (ADR-009), y
		// se autentica con la firma HMAC del aviso.
		mux.HandleFunc("POST /webhooks/fav", h.webhookFAV)
	}
	mux.Handle("GET /api/v1/stock/{sku}",
		conAPIKey(cfg.APIKeys, http.HandlerFunc(h.stock)))
	mux.HandleFunc("GET /healthz", h.healthz)
	mux.HandleFunc("GET /readyz", h.readyz)

	return conRequestLog(cfg.Logger, mux)
}

type handler struct {
	svc        ServicioStock
	ordenesSvc ServicioOrdenes
	pedidosSvc ServicioPedidos
	secreto    string
	salud      Salud
	ahora      func() time.Time
}

// cuerpoReserva es el cuerpo de POST /api/v1/stock/reservas. `cantidad` queda
// sin decodificar para poder distinguir "falta" de "no es un entero": con un
// int, un 6.5 o un "6" entre comillas darían el mismo error que un JSON roto, y
// con un json.Number el "6" entre comillas pasaría como válido.
type cuerpoReserva struct {
	SKU      string          `json:"sku"`
	Cantidad json.RawMessage `json:"cantidad"`
}

// respuestaReserva es la vista pública de una reserva. No devuelve la clave de
// idempotencia: la mandó el cliente y no agrega nada a la respuesta.
type respuestaReserva struct {
	ID       string `json:"id"`
	SKU      string `json:"sku"`
	Cantidad int    `json:"cantidad"`
	Estado   string `json:"estado"`
	CreadoEn string `json:"creado_en"`
}

func (h *handler) reservar(w http.ResponseWriter, r *http.Request) {
	var cuerpo cuerpoReserva
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCuerpo)).Decode(&cuerpo); err != nil {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido,
			"el cuerpo tiene que ser un JSON con 'sku' y 'cantidad'")
		return
	}

	sku := strings.TrimSpace(cuerpo.SKU)
	if sku == "" {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido,
			"'sku' es obligatorio")
		return
	}
	if len(cuerpo.Cantidad) == 0 {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido,
			"'cantidad' es obligatoria")
		return
	}
	// Atoi sobre el JSON crudo: rechaza 1.5, "6" entre comillas y null de una.
	cantidad, err := strconv.Atoi(string(cuerpo.Cantidad))
	if err != nil || cantidad <= 0 {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido,
			"'cantidad' debe ser un entero mayor a 0")
		return
	}
	clave := strings.TrimSpace(r.Header.Get(headerIdempotencia))
	if clave == "" {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido,
			"falta el header "+headerIdempotencia+", que hace la reserva idempotente")
		return
	}

	reserva, repetida, err := h.svc.Reservar(r.Context(), sku, cantidad, clave)
	if err != nil {
		h.escribirErrorDeNegocio(w, r, err, sku)
		return
	}

	// 200 y no 201 cuando la clave de idempotencia ya se había aplicado: el
	// reintento no creó nada (CA-13.2).
	status := http.StatusCreated
	if repetida {
		status = http.StatusOK
	}
	escribirJSON(w, status, respuestaReserva{
		ID:       reserva.ID,
		SKU:      reserva.SKU,
		Cantidad: reserva.Cantidad,
		Estado:   reserva.Estado,
		CreadoEn: reserva.CreadoEn.UTC().Format(time.RFC3339),
	})
}

func (h *handler) stock(w http.ResponseWriter, r *http.Request) {
	sku := strings.TrimSpace(r.PathValue("sku"))
	if sku == "" {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido,
			"el SKU es obligatorio")
		return
	}
	st, err := h.svc.Stock(r.Context(), sku)
	if err != nil {
		h.escribirErrorDeNegocio(w, r, err, sku)
		return
	}
	escribirJSON(w, http.StatusOK, st)
}

// cuerpoStock es el cuerpo del alta y de la modificación de stock. Los enteros
// quedan sin decodificar por lo mismo que en la reserva: con un int no se
// distingue "falta" de "no es un entero", y un 1.5 o un "3" entre comillas
// darían el mismo error que un JSON roto.
type cuerpoStock struct {
	SKU        string          `json:"sku"`
	Disponible json.RawMessage `json:"disponible"`
	Minimo     json.RawMessage `json:"minimo"`
}

// enteroNoNegativo lee uno de los campos crudos. Devuelve el valor, o el
// detalle del problem+json si no sirve.
func enteroNoNegativo(crudo json.RawMessage, campo string) (int, string) {
	if len(crudo) == 0 {
		return 0, "'" + campo + "' es obligatorio"
	}
	n, err := strconv.Atoi(string(crudo))
	if err != nil || n < 0 {
		return 0, "'" + campo + "' debe ser un entero mayor o igual a 0"
	}
	return n, ""
}

// leerCuerpoStock decodifica y valida el cuerpo del alta o de la modificación.
// Con sku vacío no exige el campo 'sku': en la modificación el SKU viaja en la
// ruta.
func leerCuerpoStock(w http.ResponseWriter, r *http.Request, conSKU bool) (sku string, disponible, minimo int, ok bool) {
	var cuerpo cuerpoStock
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCuerpo)).Decode(&cuerpo); err != nil {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido,
			"el cuerpo tiene que ser un JSON con 'disponible' y 'minimo'")
		return "", 0, 0, false
	}
	if conSKU {
		if sku = strings.TrimSpace(cuerpo.SKU); sku == "" {
			escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido, "'sku' es obligatorio")
			return "", 0, 0, false
		}
	}
	disponible, detalle := enteroNoNegativo(cuerpo.Disponible, "disponible")
	if detalle != "" {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido, detalle)
		return "", 0, 0, false
	}
	minimo, detalle = enteroNoNegativo(cuerpo.Minimo, "minimo")
	if detalle != "" {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido, detalle)
		return "", 0, 0, false
	}
	return sku, disponible, minimo, true
}

func (h *handler) crearStock(w http.ResponseWriter, r *http.Request) {
	sku, disponible, minimo, ok := leerCuerpoStock(w, r, true)
	if !ok {
		return
	}
	st, err := h.svc.CrearStock(r.Context(), sku, disponible, minimo)
	if err != nil {
		h.escribirErrorDeNegocio(w, r, err, sku)
		return
	}
	w.Header().Set("Location", "/api/v1/stock/"+st.SKU)
	escribirJSON(w, http.StatusCreated, st)
}

func (h *handler) modificarStock(w http.ResponseWriter, r *http.Request) {
	sku := strings.TrimSpace(r.PathValue("sku"))
	// PUT reemplaza los dos campos editables: pedirlos siempre evita que una
	// modificación parcial deje el mínimo en un valor que el cliente no eligió.
	_, disponible, minimo, ok := leerCuerpoStock(w, r, false)
	if !ok {
		return
	}
	st, err := h.svc.ModificarStock(r.Context(), sku, disponible, minimo)
	if err != nil {
		h.escribirErrorDeNegocio(w, r, err, sku)
		return
	}
	escribirJSON(w, http.StatusOK, st)
}

func (h *handler) eliminarStock(w http.ResponseWriter, r *http.Request) {
	sku := strings.TrimSpace(r.PathValue("sku"))
	if err := h.svc.EliminarStock(r.Context(), sku); err != nil {
		h.escribirErrorDeNegocio(w, r, err, sku)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// escribirErrorDeNegocio es la única traducción de errores del servicio a HTTP.
// Lo que no sea un error de negocio conocido se trata como falla de
// infraestructura: 503, porque el cliente puede reintentar.
func (h *handler) escribirErrorDeNegocio(w http.ResponseWriter, r *http.Request, err error, sku string) {
	var insuficiente *service.StockInsuficienteError
	switch {
	case errors.Is(err, service.ErrParametroInvalido):
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido, err.Error())
	case errors.Is(err, service.ErrProductoNoEncontrado):
		escribirProblema(w, r, http.StatusNotFound, CodigoProductoNoEncontrado,
			fmt.Sprintf("no hay stock registrado para el SKU '%s'", sku))
	case errors.Is(err, service.ErrSKUYaExiste):
		escribirProblema(w, r, http.StatusConflict, CodigoSKUYaExiste, err.Error())
	case errors.Is(err, service.ErrStockEnUso):
		escribirProblema(w, r, http.StatusConflict, CodigoStockEnUso, err.Error())
	case errors.As(err, &insuficiente):
		escribirProblema(w, r, http.StatusConflict, CodigoStockInsuficiente,
			fmt.Sprintf("se pidieron %d unidades de '%s' y hay %d disponibles",
				insuficiente.Solicitado, insuficiente.SKU, insuficiente.Disponible))
	case r.Context().Err() != nil:
		// El cliente canceló la request: no es una falla de la base.
		return
	default:
		LoggerDe(r.Context()).ErrorContext(r.Context(), "falla al operar sobre el stock", "sku", sku, "error", err.Error())
		escribirProblema(w, r, http.StatusServiceUnavailable, CodigoNoDisponible,
			"el almacenamiento de stock no está disponible; reintentar más tarde")
	}
}

func (h *handler) healthz(w http.ResponseWriter, _ *http.Request) {
	escribirJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *handler) readyz(w http.ResponseWriter, r *http.Request) {
	if err := h.salud.Ping(r.Context()); err != nil {
		if r.Context().Err() != nil {
			return // el cliente canceló la request
		}
		LoggerDe(r.Context()).ErrorContext(r.Context(), "readiness: la base no responde", "error", err.Error())
		escribirProblema(w, r, http.StatusServiceUnavailable, CodigoNoDisponible,
			"la base de datos no responde")
		return
	}
	escribirJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

package http

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/import-service/internal/catalogo"
)

// maxCuerpoCatalogo acota el cuerpo del ABM. Un alta con su catálogo entero
// entra de sobra; más que esto es un error del cliente.
const maxCuerpoCatalogo = 256 << 10 // 256 KiB

// ServicioCatalogo es lo que el adaptador necesita del ABM. Está declarada acá
// para poder probar la traducción de errores con un doble.
type ServicioCatalogo interface {
	AltaProveedor(ctx context.Context, p catalogo.ProveedorNuevo) (catalogo.Resultado, error)
	ModificarProveedor(ctx context.Context, codigo, nombre, cuit string) (catalogo.Resultado, error)
	BajaProveedor(ctx context.Context, codigo string) (catalogo.Resultado, error)
	GuardarProducto(ctx context.Context, codigo string, p catalogo.Producto) (catalogo.Resultado, error)
	BajaProducto(ctx context.Context, codigo, sku string) (catalogo.Resultado, error)
	Estado(ctx context.Context, codigo string) (catalogo.Proveedor, error)
	Estados(ctx context.Context) ([]catalogo.Proveedor, error)
}

type handlerCatalogo struct {
	svc ServicioCatalogo
	log *slog.Logger
}

// rutasCatalogo registra el ABM en el mux, detrás de la API key. Van bajo
// /api/v1/catalogo/ porque es lo que el gateway reenvía a este servicio: la
// escritura del catálogo entra por el gateway como cualquier otra operación
// pública, mientras que /estado y /sincronizar siguen siendo internos.
func rutasCatalogo(mux *http.ServeMux, svc ServicioCatalogo, apiKeys []string, log *slog.Logger) {
	h := &handlerCatalogo{svc: svc, log: log}
	conClave := func(f http.HandlerFunc) http.Handler { return conAPIKey(apiKeys, f) }

	mux.Handle("GET /api/v1/catalogo/proveedores", conClave(h.listar))
	mux.Handle("POST /api/v1/catalogo/proveedores", conClave(h.alta))
	mux.Handle("GET /api/v1/catalogo/proveedores/{codigo}", conClave(h.ver))
	mux.Handle("PUT /api/v1/catalogo/proveedores/{codigo}", conClave(h.modificar))
	mux.Handle("DELETE /api/v1/catalogo/proveedores/{codigo}", conClave(h.baja))
	mux.Handle("PUT /api/v1/catalogo/proveedores/{codigo}/productos/{sku}", conClave(h.guardarProducto))
	mux.Handle("DELETE /api/v1/catalogo/proveedores/{codigo}/productos/{sku}", conClave(h.bajaProducto))
}

// conAPIKey exige un X-API-Key de la lista configurada. Es la misma comparación
// en tiempo constante que hacen los otros servicios.
func conAPIKey(keys []string, next http.Handler) http.Handler {
	validas := make([][]byte, 0, len(keys))
	for _, k := range keys {
		validas = append(validas, []byte(k))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recibida := []byte(r.Header.Get(headerAPIKey))
		ok := false
		if len(recibida) > 0 {
			for _, k := range validas {
				if subtle.ConstantTimeCompare(recibida, k) == 1 {
					ok = true
				}
			}
		}
		if !ok {
			escribirProblema(w, r, http.StatusUnauthorized, CodigoNoAutorizado,
				"falta el header X-API-Key o no es válido")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *handlerCatalogo) listar(w http.ResponseWriter, r *http.Request) {
	estados, err := h.svc.Estados(r.Context())
	if err != nil {
		h.escribirError(w, r, err)
		return
	}
	escribirJSON(w, http.StatusOK, map[string]any{"proveedores": estados})
}

func (h *handlerCatalogo) ver(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.Estado(r.Context(), r.PathValue("codigo"))
	if err != nil {
		h.escribirError(w, r, err)
		return
	}
	escribirJSON(w, http.StatusOK, p)
}

func (h *handlerCatalogo) alta(w http.ResponseWriter, r *http.Request) {
	var cuerpo catalogo.ProveedorNuevo
	if !leerJSON(w, r, &cuerpo) {
		return
	}
	res, err := h.svc.AltaProveedor(r.Context(), cuerpo)
	if err != nil {
		h.escribirError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/catalogo/proveedores/"+res.Proveedor.Codigo)
	h.escribirResultado(w, res)
}

// cuerpoProveedor es el cuerpo de la modificación: los campos que se pueden
// cambiar sin tocar el catálogo.
type cuerpoProveedor struct {
	Nombre string `json:"nombre"`
	CUIT   string `json:"cuit"`
}

func (h *handlerCatalogo) modificar(w http.ResponseWriter, r *http.Request) {
	var cuerpo cuerpoProveedor
	if !leerJSON(w, r, &cuerpo) {
		return
	}
	res, err := h.svc.ModificarProveedor(r.Context(), r.PathValue("codigo"), cuerpo.Nombre, cuerpo.CUIT)
	if err != nil {
		h.escribirError(w, r, err)
		return
	}
	h.escribirResultado(w, res)
}

func (h *handlerCatalogo) baja(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.BajaProveedor(r.Context(), r.PathValue("codigo"))
	if err != nil {
		h.escribirError(w, r, err)
		return
	}
	h.escribirResultado(w, res)
}

func (h *handlerCatalogo) guardarProducto(w http.ResponseWriter, r *http.Request) {
	var p catalogo.Producto
	if !leerJSON(w, r, &p) {
		return
	}
	// El SKU de la ruta manda: así el PUT es idempotente sobre esa URL y no se
	// puede crear un producto distinto del que dice la dirección.
	if sku := strings.TrimSpace(r.PathValue("sku")); sku != "" {
		p.SKU = sku
	}
	res, err := h.svc.GuardarProducto(r.Context(), r.PathValue("codigo"), p)
	if err != nil {
		h.escribirError(w, r, err)
		return
	}
	h.escribirResultado(w, res)
}

func (h *handlerCatalogo) bajaProducto(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.BajaProducto(r.Context(), r.PathValue("codigo"), r.PathValue("sku"))
	if err != nil {
		h.escribirError(w, r, err)
		return
	}
	h.escribirResultado(w, res)
}

// escribirResultado devuelve 202 y no 200: el cambio quedó guardado y el evento
// publicado, pero que se vea en el ranking, en la caché y en el índice depende
// de que el consumidor lo aplique, que es asíncrono (ADR-015). El cuerpo trae
// el evento_id y la secuencia para poder seguirlo.
func (h *handlerCatalogo) escribirResultado(w http.ResponseWriter, res catalogo.Resultado) {
	escribirJSON(w, http.StatusAccepted, res)
}

// leerJSON decodifica el cuerpo y, si está mal, ya escribió el problema.
func leerJSON(w http.ResponseWriter, r *http.Request, destino any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCuerpoCatalogo)).Decode(destino); err != nil {
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido,
			"el cuerpo tiene que ser un JSON válido")
		return false
	}
	return true
}

// escribirError es la única traducción de errores del ABM a HTTP. Lo que no sea
// un error de negocio conocido se trata como falla de infraestructura: 503,
// porque el cliente puede reintentar.
func (h *handlerCatalogo) escribirError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, catalogo.ErrParametroInvalido):
		escribirProblema(w, r, http.StatusBadRequest, CodigoParametroInvalido, err.Error())
	case errors.Is(err, catalogo.ErrNoEncontrado):
		escribirProblema(w, r, http.StatusNotFound, CodigoProveedorNoEncontrado, err.Error())
	case errors.Is(err, catalogo.ErrProductoNoOfrecido):
		escribirProblema(w, r, http.StatusNotFound, CodigoProductoNoEncontrado, err.Error())
	case errors.Is(err, catalogo.ErrYaExiste):
		escribirProblema(w, r, http.StatusConflict, CodigoProveedorYaExiste, err.Error())
	case errors.Is(err, catalogo.ErrEnUso):
		escribirProblema(w, r, http.StatusConflict, CodigoProveedorEnUso, err.Error())
	case errors.Is(err, catalogo.ErrGestionado):
		escribirProblema(w, r, http.StatusConflict, CodigoProveedorGestionado, err.Error())
	case r.Context().Err() != nil:
		// El cliente canceló la request: no es una falla nuestra.
		return
	default:
		h.log.ErrorContext(r.Context(), "falla al operar sobre el catálogo", "error", err.Error())
		escribirProblema(w, r, http.StatusServiceUnavailable, CodigoNoDisponible,
			"el catálogo no está disponible; reintentar más tarde")
	}
}

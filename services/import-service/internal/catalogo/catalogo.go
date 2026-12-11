// Package catalogo es el ABM de proveedores y productos (ADR-015). Guarda el
// catálogo en MongoDB y publica cada alta, baja y modificación como un
// ListaPreciosActualizada: proveedores-service lo aplica en PostgreSQL,
// invalida la caché y reindexa la búsqueda, igual que con la importación de
// FAV. No escribe en PostgreSQL ni conoce a Redis o Meilisearch.
//
// Depende de puertos, no de MongoDB ni de RabbitMQ: los adaptadores están en
// internal/adapters.
package catalogo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/mensajeria"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/observabilidad"
)

// Operaciones que deja registradas un cambio del ABM.
const (
	OpAltaProveedor      = "alta_proveedor"
	OpModificarProveedor = "modificacion_proveedor"
	OpBajaProveedor      = "baja_proveedor"
	OpGuardarProducto    = "alta_o_modificacion_producto"
	OpBajaProducto       = "baja_producto"
)

// IDBaseABM es desde dónde numera el ABM los proveedores que da de alta sin id
// explícito. Los del seed de proveedores-service van del 1 al 11, así que
// arrancar acá deja lugar de sobra y hace evidente, mirando un id, que el
// proveedor lo creó el ABM.
const IDBaseABM int64 = 1000

// unidadPorDefecto es el default de la columna unidad en proveedores-service.
const unidadPorDefecto = "unidad"

// TimeoutPublicacionEnLinea acota cuánto espera la request al intento de
// publicar. Es más corto que el timeout del gateway hacia este servicio (3 s) a
// propósito: pasado este tiempo la operación responde 202 con
// `publicado: false` y el evento sale por el ciclo de outbox (ADR-015).
const TimeoutPublicacionEnLinea = time.Second

// Errores de negocio. El adaptador HTTP los traduce a su status y su `code`.
var (
	ErrParametroInvalido  = errors.New("parámetro inválido")
	ErrNoEncontrado       = errors.New("proveedor no encontrado")
	ErrProductoNoOfrecido = errors.New("el proveedor no ofrece ese producto")
	ErrYaExiste           = errors.New("el proveedor ya existe")
	ErrEnUso              = errors.New("el nombre o el CUIT ya están en uso")
	// ErrGestionado es el intento de editar un catálogo que gobierna otro
	// proceso: hoy, el de FAV, que lo escribe la importación.
	ErrGestionado = errors.New("el catálogo de ese proveedor no se edita a mano")
)

// Producto es un producto con la oferta de un proveedor. Es lo que viaja al
// evento como ProductoEvento + OfertaEvento.
type Producto struct {
	SKU                     string  `json:"sku" bson:"sku"`
	Nombre                  string  `json:"nombre" bson:"nombre"`
	Categoria               string  `json:"categoria" bson:"categoria"`
	Unidad                  string  `json:"unidad" bson:"unidad"`
	PrecioUnitario          float64 `json:"precio_unitario" bson:"precio_unitario"`
	DescuentoPct            float64 `json:"descuento_pct" bson:"descuento_pct"`
	CantidadMinimaDescuento int     `json:"cantidad_minima_descuento" bson:"cantidad_minima_descuento"`
	Flete                   float64 `json:"flete" bson:"flete"`
	StockDisponible         int     `json:"stock_disponible" bson:"stock_disponible"`
}

// Proveedor es el estado del catálogo de un proveedor después del último
// cambio. Es la vista que devuelve la API y la que se usa para calcular el
// próximo delta.
type Proveedor struct {
	ID        int64      `json:"id"`
	Codigo    string     `json:"codigo"`
	Nombre    string     `json:"nombre"`
	CUIT      string     `json:"cuit"`
	Secuencia int64      `json:"secuencia"`
	Productos []Producto `json:"productos"`
	// Baja es true cuando el último cambio fue la baja del proveedor. El
	// documento queda igual: es el historial del ABM.
	Baja          bool      `json:"baja"`
	ActualizadoEn time.Time `json:"actualizado_en"`
}

// Producto devuelve el producto del catálogo y si estaba.
func (p Proveedor) Producto(sku string) (Producto, bool) {
	for _, prod := range p.Productos {
		if prod.SKU == sku {
			return prod, true
		}
	}
	return Producto{}, false
}

// EventoOutbox es el evento a publicar y si ya se publicó. Es el mismo patrón
// que usa la importación: va en el mismo documento que el cambio, así las dos
// cosas se escriben juntas o no se escribe ninguna.
type EventoOutbox struct {
	Sobre       mensajeria.Sobre
	Publicado   bool
	PublicadoEn time.Time
}

// Cambio es un documento de la colección: una operación del ABM, con el estado
// del proveedor que quedó después de aplicarla y el evento que la avisa.
//
// Un documento por operación, y no un documento por proveedor que se edita, por
// dos razones: el outbox embebido necesita que cada evento tenga su documento
// (MongoDB de un nodo no tiene transacciones entre documentos), y así queda el
// historial completo del ABM para mostrar de dónde salió cada evento.
type Cambio struct {
	ID        string
	Operacion string
	Proveedor Proveedor
	CreadoEn  time.Time
	Evento    *EventoOutbox
}

// Almacen es lo que el ABM necesita de la base.
type Almacen interface {
	// UltimoCambio devuelve el cambio de mayor secuencia de ese proveedor. ok
	// es false si el proveedor nunca se tocó por el ABM.
	UltimoCambio(ctx context.Context, codigo string) (c Cambio, ok bool, err error)
	// Estados devuelve el estado actual de cada proveedor del ABM.
	Estados(ctx context.Context) ([]Proveedor, error)
	// ProximoProveedorID devuelve un id libre para un proveedor nuevo.
	ProximoProveedorID(ctx context.Context) (int64, error)
	// Guardar inserta el cambio con su evento, en una sola escritura.
	Guardar(ctx context.Context, c Cambio) error
	// Pendientes devuelve los cambios con el evento sin publicar, por
	// secuencia ascendente.
	Pendientes(ctx context.Context, limite int) ([]Cambio, error)
	MarcarPublicado(ctx context.Context, id string, en time.Time) error
}

// Publicador es lo que se necesita del broker.
type Publicador interface {
	Publicar(ctx context.Context, clave string, s mensajeria.Sobre) error
}

// Config son las dependencias del servicio.
type Config struct {
	Almacen    Almacen
	Publicador Publicador
	Logger     *slog.Logger
	// Gestionados son los códigos de proveedor que el ABM no puede tocar
	// porque los escribe otro proceso. Va "fav": su catálogo lo gobierna la
	// importación, y la sincronización siguiente revertiría el cambio
	// (ADR-015).
	Gestionados []string
	// Ahora se inyecta para los tests.
	Ahora func() time.Time
}

// Servicio implementa el ABM.
type Servicio struct {
	almacen     Almacen
	publicador  Publicador
	log         *slog.Logger
	gestionados map[string]bool
	ahora       func() time.Time
}

// NuevoServicio arma el ABM.
func NuevoServicio(cfg Config) *Servicio {
	s := &Servicio{
		almacen:     cfg.Almacen,
		publicador:  cfg.Publicador,
		log:         cfg.Logger,
		gestionados: map[string]bool{},
		ahora:       cfg.Ahora,
	}
	for _, c := range cfg.Gestionados {
		if c = normalizarCodigo(c); c != "" {
			s.gestionados[c] = true
		}
	}
	if s.ahora == nil {
		s.ahora = time.Now
	}
	return s
}

// Resultado es lo que devuelve cada operación del ABM.
type Resultado struct {
	Proveedor Proveedor `json:"proveedor"`
	EventoID  string    `json:"evento_id"`
	Secuencia int64     `json:"secuencia"`
	// Publicado es false si el broker no estaba: el evento queda en el outbox
	// y lo publica el ciclo de fondo.
	Publicado bool `json:"publicado"`
}

// ProveedorNuevo es el cuerpo de un alta.
type ProveedorNuevo struct {
	Codigo string `json:"codigo"`
	Nombre string `json:"nombre"`
	CUIT   string `json:"cuit"`
	// ID es opcional. Sin id, el ABM asigna uno desde IDBaseABM. Con id se
	// declara un proveedor que ya existe en proveedores-service —los del
	// seed—, y desde ese momento el ABM también gobierna su catálogo.
	ID        int64      `json:"id"`
	Productos []Producto `json:"productos"`
}

// AltaProveedor da de alta un proveedor y, si vienen, sus productos.
func (s *Servicio) AltaProveedor(ctx context.Context, p ProveedorNuevo) (Resultado, error) {
	codigo := normalizarCodigo(p.Codigo)
	nombre, cuit := strings.TrimSpace(p.Nombre), strings.TrimSpace(p.CUIT)
	switch {
	case codigo == "":
		return Resultado{}, fmt.Errorf("%w: 'codigo' es obligatorio", ErrParametroInvalido)
	case nombre == "":
		return Resultado{}, fmt.Errorf("%w: 'nombre' es obligatorio", ErrParametroInvalido)
	// El CUIT es obligatorio solo para un proveedor nuevo. Con un id explícito
	// se está adoptando uno que ya existe en proveedores-service —los del
	// seed—, y su CUIT ya está en PostgreSQL: el upsert del consumidor no pisa
	// el que hay si el del evento viene vacío. Pedirlo obligaría a conocer un
	// dato que el ABM no tiene por qué saber.
	case cuit == "" && p.ID == 0:
		return Resultado{}, fmt.Errorf("%w: 'cuit' es obligatorio para un proveedor nuevo", ErrParametroInvalido)
	case p.ID < 0:
		return Resultado{}, fmt.Errorf("%w: 'id' no puede ser negativo", ErrParametroInvalido)
	}
	if err := s.gestionado(codigo); err != nil {
		return Resultado{}, err
	}
	productos, err := validarProductos(p.Productos)
	if err != nil {
		return Resultado{}, err
	}

	actual, existe, err := s.almacen.UltimoCambio(ctx, codigo)
	if err != nil {
		return Resultado{}, err
	}
	if existe && !actual.Proveedor.Baja {
		return Resultado{}, fmt.Errorf("%w: '%s' ya está dado de alta", ErrYaExiste, codigo)
	}
	if err := s.libreElNombre(ctx, codigo, nombre, cuit); err != nil {
		return Resultado{}, err
	}

	id := p.ID
	switch {
	case id > 0:
	case existe:
		// Un alta después de una baja reusa el id que ya tenía.
		id = actual.Proveedor.ID
	default:
		if id, err = s.almacen.ProximoProveedorID(ctx); err != nil {
			return Resultado{}, err
		}
	}

	estado := Proveedor{ID: id, Codigo: codigo, Nombre: nombre, CUIT: cuit, Productos: productos}
	datos := mensajeria.ListaPreciosActualizada{
		Proveedor: proveedorEvento(estado),
		Motivo:    mensajeria.MotivoABM,
		Productos: productosEvento(productos),
		Ofertas:   ofertasEvento(productos),
	}
	return s.aplicar(ctx, OpAltaProveedor, actual, estado, datos)
}

// ModificarProveedor cambia el nombre o el CUIT. No toca los productos.
func (s *Servicio) ModificarProveedor(ctx context.Context, codigo, nombre, cuit string) (Resultado, error) {
	actual, err := s.vigente(ctx, codigo)
	if err != nil {
		return Resultado{}, err
	}
	estado := actual.Proveedor
	if nombre = strings.TrimSpace(nombre); nombre != "" {
		estado.Nombre = nombre
	}
	if cuit = strings.TrimSpace(cuit); cuit != "" {
		estado.CUIT = cuit
	}
	if estado.Nombre == actual.Proveedor.Nombre && estado.CUIT == actual.Proveedor.CUIT {
		return Resultado{}, fmt.Errorf("%w: no hay nada que cambiar; se esperaba 'nombre' o 'cuit'", ErrParametroInvalido)
	}
	if err := s.libreElNombre(ctx, estado.Codigo, estado.Nombre, estado.CUIT); err != nil {
		return Resultado{}, err
	}

	// Sin ofertas: el evento solo trae la identidad del proveedor, y el
	// consumidor actualiza su fila.
	datos := mensajeria.ListaPreciosActualizada{
		Proveedor: proveedorEvento(estado),
		Motivo:    mensajeria.MotivoABM,
	}
	return s.aplicar(ctx, OpModificarProveedor, actual, estado, datos)
}

// BajaProveedor retira al proveedor y todas sus ofertas.
func (s *Servicio) BajaProveedor(ctx context.Context, codigo string) (Resultado, error) {
	actual, err := s.vigente(ctx, codigo)
	if err != nil {
		return Resultado{}, err
	}
	// La baja completa borra el proveedor y todas sus ofertas de PostgreSQL. Para
	// uno adoptado del catálogo original —id por debajo de IDBaseABM— eso
	// destruiría datos que el ABM no creó y no puede reponer: el ABM solo conoce
	// lo que declaró, no el catálogo que ya estaba. Adoptarlo da permiso para
	// editar sus ofertas, no para borrarle lo que no declaró. Sus productos se
	// dan de baja de a uno con BajaProducto, que sí es reversible.
	if actual.Proveedor.ID > 0 && actual.Proveedor.ID < IDBaseABM {
		return Resultado{}, fmt.Errorf("%w: '%s' viene del catálogo original (id %d): la baja borraría ofertas que el ABM no declaró; dá de baja sus productos de a uno",
			ErrGestionado, codigo, actual.Proveedor.ID)
	}
	estado := actual.Proveedor
	estado.Productos = nil
	estado.Baja = true

	// Completa sin ofertas es lo que borra todo el catálogo del proveedor; el
	// consumidor borra después su fila. BorrarProductosSinOfertas limpia los
	// productos que se queden sin ninguna oferta de nadie.
	datos := mensajeria.ListaPreciosActualizada{
		Proveedor:                 proveedorEvento(actual.Proveedor),
		Motivo:                    mensajeria.MotivoABM,
		Completa:                  true,
		ProveedorBaja:             true,
		BorrarProductosSinOfertas: true,
	}
	return s.aplicar(ctx, OpBajaProveedor, actual, estado, datos)
}

// GuardarProducto da de alta o modifica un producto del catálogo de un
// proveedor. Es idempotente: mandarlo dos veces con los mismos valores deja lo
// mismo (dos eventos, el segundo sin efecto visible).
func (s *Servicio) GuardarProducto(ctx context.Context, codigo string, p Producto) (Resultado, error) {
	actual, err := s.vigente(ctx, codigo)
	if err != nil {
		return Resultado{}, err
	}
	productos, err := validarProductos([]Producto{p})
	if err != nil {
		return Resultado{}, err
	}
	nuevo := productos[0]

	estado := actual.Proveedor
	estado.Productos = conProducto(estado.Productos, nuevo)
	datos := mensajeria.ListaPreciosActualizada{
		Proveedor: proveedorEvento(estado),
		Motivo:    mensajeria.MotivoABM,
		Productos: productosEvento(productos),
		Ofertas:   ofertasEvento(productos),
	}
	return s.aplicar(ctx, OpGuardarProducto, actual, estado, datos)
}

// BajaProducto saca el producto del catálogo del proveedor. La oferta se borra
// siempre; el producto, solo si no le queda ninguna oferta de ningún proveedor,
// y eso lo decide el consumidor, que es el único que ve a todos.
func (s *Servicio) BajaProducto(ctx context.Context, codigo, sku string) (Resultado, error) {
	actual, err := s.vigente(ctx, codigo)
	if err != nil {
		return Resultado{}, err
	}
	sku = strings.TrimSpace(sku)
	if sku == "" {
		return Resultado{}, fmt.Errorf("%w: el SKU es obligatorio", ErrParametroInvalido)
	}
	if _, hay := actual.Proveedor.Producto(sku); !hay {
		return Resultado{}, fmt.Errorf("%w: '%s' no ofrece '%s'", ErrProductoNoOfrecido, codigo, sku)
	}

	estado := actual.Proveedor
	estado.Productos = sinProducto(estado.Productos, sku)
	datos := mensajeria.ListaPreciosActualizada{
		Proveedor:                 proveedorEvento(estado),
		Motivo:                    mensajeria.MotivoABM,
		Bajas:                     []string{sku},
		BorrarProductosSinOfertas: true,
	}
	return s.aplicar(ctx, OpBajaProducto, actual, estado, datos)
}

// Estado devuelve el catálogo vigente de un proveedor.
func (s *Servicio) Estado(ctx context.Context, codigo string) (Proveedor, error) {
	actual, err := s.vigente(ctx, codigo)
	if err != nil {
		return Proveedor{}, err
	}
	return actual.Proveedor, nil
}

// Estados devuelve el catálogo vigente de todos los proveedores del ABM.
func (s *Servicio) Estados(ctx context.Context) ([]Proveedor, error) {
	return s.almacen.Estados(ctx)
}

// PublicarPendientes reintenta los eventos que quedaron sin publicar. Lo llama
// el ciclo de fondo. Se corta en el primero que falla, para no publicar un
// cambio más nuevo antes que uno más viejo del mismo proveedor.
func (s *Servicio) PublicarPendientes(ctx context.Context, limite int) (int, error) {
	pendientes, err := s.almacen.Pendientes(ctx, limite)
	if err != nil {
		return 0, err
	}
	publicados := 0
	for _, c := range pendientes {
		if c.Evento == nil {
			continue
		}
		if err := s.publicar(ctx, c); err != nil {
			return publicados, err
		}
		publicados++
	}
	return publicados, nil
}

// aplicar guarda el cambio y trata de publicarlo en el acto. Si el broker no
// está, la operación igual queda hecha y el ciclo de fondo publica después: es
// el patrón outbox, y es la razón por la que la respuesta dice si se publicó.
func (s *Servicio) aplicar(ctx context.Context, op string, actual Cambio, estado Proveedor,
	datos mensajeria.ListaPreciosActualizada) (Resultado, error) {

	estado.Secuencia = actual.Proveedor.Secuencia + 1
	estado.ActualizadoEn = s.ahora().UTC()
	datos.Secuencia = estado.Secuencia
	datos.ImportacionID = "" // no hay importación: el cambio lo hizo el ABM

	sobre, err := mensajeria.NuevoSobre(ctx, mensajeria.TipoListaPreciosActualizada,
		mensajeria.VersionListaPreciosActualizada, estado.ActualizadoEn,
		observabilidad.RequestIDDe(ctx), datos)
	if err != nil {
		return Resultado{}, err
	}

	cambio := Cambio{
		ID:        mensajeria.NuevoID(),
		Operacion: op,
		Proveedor: estado,
		CreadoEn:  estado.ActualizadoEn,
		Evento:    &EventoOutbox{Sobre: sobre},
	}
	if err := s.almacen.Guardar(ctx, cambio); err != nil {
		return Resultado{}, err
	}

	res := Resultado{Proveedor: estado, EventoID: sobre.EventoID, Secuencia: estado.Secuencia}
	if err := s.publicarEnLinea(ctx, cambio); err != nil {
		// El cambio ya está guardado: no es un error de la operación.
		s.log.WarnContext(ctx, "el cambio quedó en el outbox: no se pudo publicar todavía",
			"operacion", op, "proveedor", estado.Codigo, "evento_id", sobre.EventoID, "error", err.Error())
		return res, nil
	}
	res.Publicado = true
	s.log.InfoContext(ctx, "cambio de catálogo publicado", "operacion", op,
		"proveedor", estado.Codigo, "proveedor_id", estado.ID,
		"secuencia", estado.Secuencia, "evento_id", sobre.EventoID)
	return res, nil
}

// ErrSinPublicarTodavia dice que el broker no contestó dentro del tiempo que la
// request puede esperar. No es una falla de la operación: el cambio ya está
// guardado y el evento sale por el ciclo de outbox.
var ErrSinPublicarTodavia = errors.New("el broker no respondió en el acto")

// publicarEnLinea intenta publicar sin hacer esperar al cliente.
//
// Publicar en el acto es una optimización; la garantía es el outbox. El
// publicador abre la conexión con sus propios timeouts —5 s de confirmación, y
// un dial que no mira el contexto—, así que con el broker caído el intento
// tarda más que los 3 s que el gateway le da a este servicio y el cliente
// recibiría un 504 por un cambio que salió bien. Por eso el intento corre en
// otra goroutine y la request no lo espera más de TimeoutPublicacionEnLinea.
//
// La goroutine sigue hasta terminar, con un contexto que no se cancela al
// responder: si el broker contesta tarde, el evento queda marcado como
// publicado igual. Y si en el medio el ciclo de outbox lo publica también, el
// consumidor descarta el duplicado por `evento_id`.
func (s *Servicio) publicarEnLinea(ctx context.Context, c Cambio) error {
	hecho := make(chan error, 1)
	go func() { hecho <- s.publicar(context.WithoutCancel(ctx), c) }()
	select {
	case err := <-hecho:
		return err
	case <-time.After(TimeoutPublicacionEnLinea):
		return ErrSinPublicarTodavia
	}
}

func (s *Servicio) publicar(ctx context.Context, c Cambio) error {
	if err := s.publicador.Publicar(ctx, mensajeria.ClaveListaPrecios, c.Evento.Sobre); err != nil {
		return err
	}
	return s.almacen.MarcarPublicado(ctx, c.ID, s.ahora().UTC())
}

// vigente devuelve el último cambio de un proveedor que esté dado de alta.
func (s *Servicio) vigente(ctx context.Context, codigo string) (Cambio, error) {
	codigo = normalizarCodigo(codigo)
	if codigo == "" {
		return Cambio{}, fmt.Errorf("%w: el código del proveedor es obligatorio", ErrParametroInvalido)
	}
	if err := s.gestionado(codigo); err != nil {
		return Cambio{}, err
	}
	actual, existe, err := s.almacen.UltimoCambio(ctx, codigo)
	if err != nil {
		return Cambio{}, err
	}
	if !existe || actual.Proveedor.Baja {
		return Cambio{}, fmt.Errorf("%w: '%s'", ErrNoEncontrado, codigo)
	}
	return actual, nil
}

func (s *Servicio) gestionado(codigo string) error {
	if s.gestionados[codigo] {
		return fmt.Errorf("%w: el catálogo de '%s' lo escribe la importación y la sincronización "+
			"siguiente revertiría el cambio", ErrGestionado, codigo)
	}
	return nil
}

// libreElNombre chequea acá lo que en proveedores-service son columnas UNIQUE.
// Si no se chequeara, el evento se publicaría igual y la transacción del
// consumidor fallaría: el cambio terminaría en la cola de fallidos y quien lo
// pidió se habría quedado con un 202 (ADR-015).
func (s *Servicio) libreElNombre(ctx context.Context, codigo, nombre, cuit string) error {
	estados, err := s.almacen.Estados(ctx)
	if err != nil {
		return err
	}
	for _, p := range estados {
		if p.Codigo == codigo || p.Baja {
			continue
		}
		// El vacío no es un valor: significa "no lo declaro", y lo declaran todos
		// los proveedores adoptados del catálogo original, que no traen CUIT.
		// Compararlo chocaría entre sí y haría que solo se pueda adoptar uno.
		if nombre != "" && strings.EqualFold(p.Nombre, nombre) {
			return fmt.Errorf("%w: el nombre '%s' ya lo usa '%s'", ErrEnUso, nombre, p.Codigo)
		}
		if cuit != "" && p.CUIT == cuit {
			return fmt.Errorf("%w: el CUIT '%s' ya lo usa '%s'", ErrEnUso, cuit, p.Codigo)
		}
	}
	return nil
}

// --- traducción al evento -------------------------------------------------------

func proveedorEvento(p Proveedor) mensajeria.ProveedorEvento {
	return mensajeria.ProveedorEvento{ID: p.ID, Codigo: p.Codigo, Nombre: p.Nombre, CUIT: p.CUIT}
}

func productosEvento(ps []Producto) []mensajeria.ProductoEvento {
	out := make([]mensajeria.ProductoEvento, 0, len(ps))
	for _, p := range ps {
		out = append(out, mensajeria.ProductoEvento{
			SKU: p.SKU, Nombre: p.Nombre, Categoria: p.Categoria, Unidad: p.Unidad,
		})
	}
	return out
}

func ofertasEvento(ps []Producto) []mensajeria.OfertaEvento {
	out := make([]mensajeria.OfertaEvento, 0, len(ps))
	for _, p := range ps {
		out = append(out, mensajeria.OfertaEvento{
			ProductoSKU:             p.SKU,
			PrecioUnitario:          p.PrecioUnitario,
			DescuentoPct:            p.DescuentoPct,
			CantidadMinimaDescuento: p.CantidadMinimaDescuento,
			Flete:                   p.Flete,
			StockDisponible:         p.StockDisponible,
		})
	}
	return out
}

// --- helpers --------------------------------------------------------------------

// normalizarCodigo deja el código en minúsculas y sin espacios: es parte de la
// URL, así que "Andes" y "andes" tienen que ser el mismo proveedor.
func normalizarCodigo(c string) string {
	return strings.ToLower(strings.TrimSpace(c))
}

// validarProductos rechaza lo que el consumidor rechazaría, para que el error
// llegue como un 400 y no termine en la cola de fallidos.
func validarProductos(ps []Producto) ([]Producto, error) {
	out := make([]Producto, 0, len(ps))
	vistos := map[string]bool{}
	for _, p := range ps {
		p.SKU = strings.TrimSpace(p.SKU)
		p.Nombre = strings.TrimSpace(p.Nombre)
		p.Categoria = strings.TrimSpace(p.Categoria)
		p.Unidad = strings.TrimSpace(p.Unidad)
		if p.Unidad == "" {
			p.Unidad = unidadPorDefecto
		}
		switch {
		case p.SKU == "":
			return nil, fmt.Errorf("%w: 'sku' es obligatorio", ErrParametroInvalido)
		case p.Nombre == "":
			return nil, fmt.Errorf("%w: '%s' necesita 'nombre'", ErrParametroInvalido, p.SKU)
		case p.Categoria == "":
			return nil, fmt.Errorf("%w: '%s' necesita 'categoria'", ErrParametroInvalido, p.SKU)
		case p.PrecioUnitario < 0 || p.Flete < 0:
			return nil, fmt.Errorf("%w: '%s' tiene importes negativos", ErrParametroInvalido, p.SKU)
		case p.DescuentoPct < 0 || p.DescuentoPct > 100:
			return nil, fmt.Errorf("%w: el descuento de '%s' tiene que ir entre 0 y 100", ErrParametroInvalido, p.SKU)
		case p.CantidadMinimaDescuento < 0 || p.StockDisponible < 0:
			return nil, fmt.Errorf("%w: '%s' tiene cantidades negativas", ErrParametroInvalido, p.SKU)
		case vistos[p.SKU]:
			return nil, fmt.Errorf("%w: '%s' viene dos veces", ErrParametroInvalido, p.SKU)
		}
		vistos[p.SKU] = true
		out = append(out, p)
	}
	return out, nil
}

func conProducto(ps []Producto, nuevo Producto) []Producto {
	out := make([]Producto, 0, len(ps)+1)
	reemplazado := false
	for _, p := range ps {
		if p.SKU == nuevo.SKU {
			out, reemplazado = append(out, nuevo), true
			continue
		}
		out = append(out, p)
	}
	if !reemplazado {
		out = append(out, nuevo)
	}
	return out
}

func sinProducto(ps []Producto, sku string) []Producto {
	out := make([]Producto, 0, len(ps))
	for _, p := range ps {
		if p.SKU != sku {
			out = append(out, p)
		}
	}
	return out
}

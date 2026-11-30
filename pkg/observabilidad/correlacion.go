package observabilidad

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
)

// HeaderRequestID es el header con el que viaja el id de correlación entre los
// servicios. Lo resuelve el api-gateway en la entrada —si el cliente no lo
// manda, lo genera— y de ahí en adelante nadie lo cambia: cada servicio lo
// reenvía tal cual al siguiente, lo devuelve en su respuesta y lo pone en todas
// sus líneas de log como `request_id`. Es lo que permite seguir una
// comunicación completa en los logs de los cuatro servicios (ADR-011).
//
// El `traceparent` de W3C cumple la misma función para Jaeger, pero cambia en
// cada salto (cada span tiene su id): el que no cambia, y el que puede copiar y
// pegar una persona, es este.
const HeaderRequestID = "X-Request-ID"

// MaxLongitudRequestID evita que un cliente inyecte valores enormes en los
// logs de todos los servicios.
const MaxLongitudRequestID = 128

type claveRequestID struct{}

// ConRequestID deja el id en el contexto, para que lo encuentren los clientes
// HTTP salientes y el publicador de eventos sin tener que pasarlo por
// parámetro en cada capa.
func ConRequestID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, claveRequestID{}, id)
}

// RequestIDDe devuelve el id del contexto, o "" si no hay. Un trabajo de fondo
// que no nace de una request empieza sin id: el que lo arranca le pone uno con
// NuevoRequestID.
func RequestIDDe(ctx context.Context) string {
	id, _ := ctx.Value(claveRequestID{}).(string)
	return id
}

// NuevoRequestID devuelve 16 bytes al azar en hexadecimal: 32 caracteres. Es el
// mismo formato en los cuatro servicios, así que una línea de log no delata
// quién generó el id.
func NuevoRequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// RequestIDValido acepta el id que vino de afuera: ASCII imprimible sin
// espacios y acotado. Si no es válido, quien lo recibe genera uno nuevo en
// lugar de propagar basura a los logs de todos.
func RequestIDValido(id string) bool {
	if id == "" || len(id) > MaxLongitudRequestID {
		return false
	}
	for _, c := range id {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// transporteConRequestID agrega el header a cada request saliente.
type transporteConRequestID struct {
	siguiente http.RoundTripper
}

// TransporteConRequestID envuelve un transporte para que toda llamada saliente
// lleve el id de correlación del contexto. Va por acá y no en cada cliente
// porque así ninguna llamada se puede olvidar de propagarlo: es el equivalente,
// para el id, de lo que otelhttp hace con el `traceparent`.
//
// Si la request ya trae el header puesto a mano, se respeta; si el contexto no
// tiene id, no se agrega nada.
func TransporteConRequestID(siguiente http.RoundTripper) http.RoundTripper {
	if siguiente == nil {
		siguiente = http.DefaultTransport
	}
	return &transporteConRequestID{siguiente: siguiente}
}

func (t *transporteConRequestID) RoundTrip(r *http.Request) (*http.Response, error) {
	id := RequestIDDe(r.Context())
	if id != "" && r.Header.Get(HeaderRequestID) == "" {
		// Clonar: RoundTrip no puede modificar la request que recibe.
		r = r.Clone(r.Context())
		r.Header.Set(HeaderRequestID, id)
	}
	return t.siguiente.RoundTrip(r)
}

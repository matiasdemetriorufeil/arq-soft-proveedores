package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// prefijoStock es todo lo que el gateway publica de stock-service: consultar
// stock, reservar, el ABM de stock (/api/v1/stock/productos, HU-16) y ver o
// mover las órdenes de reposición. Es un prefijo y no una lista de rutas, así
// que una ruta nueva debajo de /api/v1/stock/ no necesita tocar el gateway. El
// webhook de FAV (/webhooks/fav) queda afuera a propósito: FAV lo llama
// directo, nunca por el gateway (ADR-009).
const prefijoStock = "/api/v1/stock/"

// prefijoCatalogo es el ABM de proveedores y productos, que vive en
// import-service (ADR-015). Es la única parte de ese servicio que se publica:
// /estado y /sincronizar siguen siendo internos, para operar el servicio.
const prefijoCatalogo = "/api/v1/catalogo/"

// proxyDirecto reenvía a una única instancia, sin balanceo ni reintento: lo
// usan stock-service y el ABM de catálogo, que son POST/PUT/DELETE. Aunque la
// reserva es idempotente por Idempotency-Key, reintentarla es decisión del
// cliente, que es quien tiene la clave; y un alta del ABM no se repite sola.
type proxyDirecto struct {
	nombre  string
	destino *url.URL
	reverse *httputil.ReverseProxy
	timeout time.Duration
}

type ctxErrStock struct{}

func nuevoProxyDirecto(nombre string, destino *url.URL, timeout time.Duration, log *slog.Logger) *proxyDirecto {
	p := &proxyDirecto{nombre: nombre, destino: destino, timeout: timeout}
	p.reverse = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(destino)
			// SetURL une el path del destino con el de la request; el destino
			// no tiene path, así que queda el mismo /api/v1/stock/...
			pr.Out.Host = destino.Host
			pr.SetXForwarded()
			pr.Out.Header.Set(headerRequestID, requestIDDe(pr.In.Context()))
		},
		Transport:      otelhttp.NewTransport(http.DefaultTransport),
		ModifyResponse: limpiarRequestID,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if e, ok := r.Context().Value(ctxErrStock{}).(*error); ok {
				*e = err
			}
		},
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
	return p
}

func (p *proxyDirecto) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), p.timeout)
	defer cancel()
	var errUpstream error
	ctx = context.WithValue(ctx, ctxErrStock{}, &errUpstream)
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("upstream", p.destino.Host))

	rw := &respuestaConEstado{ResponseWriter: w}
	p.reverse.ServeHTTP(rw, r.WithContext(ctx))
	if errUpstream == nil || rw.status != 0 || r.Context().Err() != nil {
		return
	}

	LoggerDe(ctx).ErrorContext(ctx, "falla al reenviar al upstream",
		"servicio", p.nombre, "upstream", p.destino.Host, "error", errUpstream.Error())
	trace.SpanFromContext(ctx).RecordError(errUpstream)
	if errors.Is(errUpstream, context.DeadlineExceeded) {
		escribirProblema(w, r, http.StatusGatewayTimeout, CodigoNoDisponible,
			p.nombre+" no respondió dentro del tiempo límite; reintentar más tarde")
		return
	}
	escribirProblema(w, r, http.StatusBadGateway, CodigoNoDisponible,
		"no se pudo contactar a "+p.nombre+"; reintentar más tarde")
}

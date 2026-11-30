package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/observabilidad"
)

type ctxKey int

const (
	ctxLogger ctxKey = iota
	ctxIntento
	ctxIdentidad
)

// nombreTracer identifica a la librería que instrumenta, no al servicio: el
// nombre del servicio va en el `resource` de las trazas.
const nombreTracer = "github.com/matiasdemetriorufeil/arq-soft-proveedores/services/api-gateway"

// statusClienteCerro se registra (no se envía) cuando el cliente cancela antes
// de recibir respuesta; sigue la convención 499 de nginx, igual que el servicio.
const statusClienteCerro = 499

// El id de correlación lo resuelve este servicio —es la entrada del sistema— y
// de acá en adelante lo propaga todo el mundo. Las piezas son del paquete
// compartido para que los cuatro servicios usen el mismo header, el mismo
// formato y la misma validación (ADR-011).
func requestIDDe(ctx context.Context) string {
	return observabilidad.RequestIDDe(ctx)
}

// LoggerDe devuelve el logger de la request (con request_id) o el default.
func LoggerDe(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(ctxLogger).(*slog.Logger); ok {
		return l
	}
	return slog.Default()
}

type respuestaConEstado struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *respuestaConEstado) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *respuestaConEstado) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

// Unwrap deja que http.ResponseController y httputil.ReverseProxy lleguen al
// ResponseWriter real (Flush, deadlines) a través del envoltorio.
func (r *respuestaConEstado) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// statusObservado es el status que efectivamente vio el cliente: si el handler
// no escribió nada, net/http manda 200, salvo que el cliente se haya ido.
func (r *respuestaConEstado) statusObservado(req *http.Request) int {
	if r.status != 0 {
		return r.status
	}
	if req.Context().Err() != nil {
		return statusClienteCerro
	}
	return http.StatusOK
}

// conObservabilidad es lo primero que toca la request: continúa la traza que
// venga en el `traceparent` (o abre una nueva) con el span padre de todo el
// flujo, resuelve el X-Request-ID, deja en el contexto un logger que ya trae
// `request_id` —y `trace_id`, porque el span está en ese contexto— y al cerrar
// registra una línea por request.
func conObservabilidad(base *slog.Logger, m *metricas, next http.Handler) http.Handler {
	tracer := otel.Tracer(nombreTracer)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inicio := time.Now()

		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := tracer.Start(ctx, r.Method+" "+r.URL.Path, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()

		id := r.Header.Get(headerRequestID)
		if !observabilidad.RequestIDValido(id) {
			id = observabilidad.NuevoRequestID()
		}
		// Se devuelve siempre, también en los errores: es la forma que tiene el
		// cliente de encontrar su request en los logs y en Jaeger.
		w.Header().Set(headerRequestID, id)
		span.SetAttributes(
			attribute.String("request_id", id),
			attribute.String("http.request.method", r.Method),
			attribute.String("url.path", r.URL.Path),
		)

		// El `request_id` no se agrega con With: el handler del logger lo saca
		// del contexto y lo pone en toda línea que se emita con él, también en
		// las de los paquetes que no tienen este logger a mano.
		log := base
		ctx = observabilidad.ConRequestID(ctx, id)
		ctx = context.WithValue(ctx, ctxLogger, log)

		rw := &respuestaConEstado{ResponseWriter: w}
		// El mux anota en esta misma request el patrón que eligió
		// (r.Pattern): es la etiqueta `ruta` de las métricas.
		interna := r.WithContext(ctx)
		next.ServeHTTP(rw, interna)

		status := rw.statusObservado(r)
		m.observar(interna.Pattern, r.Method, status, time.Since(inicio))
		span.SetAttributes(attribute.Int("http.response.status_code", status))
		if status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(status))
		}

		nivel := slog.LevelInfo
		switch {
		case status >= http.StatusInternalServerError:
			nivel = slog.LevelError
		case status >= http.StatusBadRequest:
			nivel = slog.LevelWarn
		}
		log.LogAttrs(ctx, nivel, "request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.String("query", r.URL.RawQuery),
			slog.Int("status", status),
			slog.Int("bytes", rw.bytes),
			slog.Float64("duration_ms", float64(time.Since(inicio).Microseconds())/1000),
			slog.String("remote_addr", r.RemoteAddr),
		)
	})
}

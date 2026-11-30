package http

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/observabilidad"
)

// statusClienteCerro se registra (no se envía) cuando el cliente cancela la
// request antes de recibir respuesta; sigue la convención 499 de nginx.
const statusClienteCerro = 499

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

// conRequestLog toma X-Request-ID (o genera uno), lo devuelve en la respuesta,
// lo deja en el contexto y registra una línea por request. Es el mismo
// middleware que los otros servicios: import-service también lo necesita porque
// un disparo manual de la importación, o un alta del ABM, tiene que poder
// seguirse en los logs hasta el consumidor del evento (ADR-011).
//
// El `request_id` de cada línea lo agrega el handler del logger desde el
// contexto, así que acá no hace falta un With por request.
func conRequestLog(base *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inicio := time.Now()
		id := r.Header.Get(observabilidad.HeaderRequestID)
		if !observabilidad.RequestIDValido(id) {
			id = observabilidad.NuevoRequestID()
		}
		w.Header().Set(observabilidad.HeaderRequestID, id)
		ctx := observabilidad.ConRequestID(r.Context(), id)

		rw := &respuestaConEstado{ResponseWriter: w}
		next.ServeHTTP(rw, r.WithContext(ctx))
		if rw.status == 0 {
			rw.status = http.StatusOK
			if r.Context().Err() != nil {
				rw.status = statusClienteCerro
			}
		}

		nivel := slog.LevelInfo
		if rw.status >= 500 {
			nivel = slog.LevelError
		} else if rw.status >= 400 {
			nivel = slog.LevelWarn
		}
		base.LogAttrs(ctx, nivel, "request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rw.status),
			slog.Int("bytes", rw.bytes),
			slog.Float64("duration_ms", float64(time.Since(inicio).Microseconds())/1000),
			slog.String("remote_addr", r.RemoteAddr),
		)
	})
}

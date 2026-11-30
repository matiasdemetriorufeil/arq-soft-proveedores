// Package observabilidad da a todos los servicios del repo la misma forma de
// observarse: un logger JSON correlacionado con las trazas y la inicialización
// de OpenTelemetry. No importa nada de los servicios, para que cualquiera de
// ellos pueda adoptarlo.
package observabilidad

import (
	"context"
	"io"
	"log/slog"
	"os"

	"go.opentelemetry.io/otel/trace"
)

// NuevoLogger devuelve un logger JSON sobre stdout con el atributo `service`,
// que agrega a toda línea emitida con contexto el `request_id` de la
// comunicación y, si hay un span válido, el `trace_id` y el `span_id`. Es la
// correlación completa: con el `request_id` que devuelve el gateway se
// encuentran las líneas de los cuatro servicios, y con su `trace_id` la traza
// en Jaeger.
//
// La correlación solo aparece en los métodos que reciben contexto
// (`InfoContext`, `ErrorContext`, `LogAttrs`); `log.Info(...)` emite la línea
// sin ids porque no hay de dónde leerlos.
func NuevoLogger(servicio string) *slog.Logger {
	return nuevoLoggerEn(os.Stdout, servicio)
}

// nuevoLoggerEn es NuevoLogger con la salida explícita, para los tests.
func nuevoLoggerEn(w io.Writer, servicio string) *slog.Logger {
	return slog.New(ConCorrelacion(slog.NewJSONHandler(w, nil))).
		With("service", servicio)
}

// ConCorrelacion envuelve un slog.Handler para que agregue los ids de
// correlación que estén en el contexto. Es lo que hace NuevoLogger por dentro,
// expuesto aparte para quien necesita otra salida: un test que inspecciona las
// líneas tiene que armar su logger con esto, porque si no lo hace no está
// probando el logger que corre en producción.
func ConCorrelacion(siguiente slog.Handler) slog.Handler {
	return &handlerTrazas{siguiente: siguiente}
}

// handlerTrazas envuelve a otro slog.Handler y le agrega los ids con los que se
// sigue una comunicación. Va acá y no en cada llamada porque Handle recibe el
// context.Context: así todo el que loguea queda correlacionado sin tener que
// acordarse de los ids, también dentro de un consumidor de eventos o de un
// ciclo de fondo.
type handlerTrazas struct {
	siguiente slog.Handler
}

func (h *handlerTrazas) Enabled(ctx context.Context, nivel slog.Level) bool {
	return h.siguiente.Enabled(ctx, nivel)
}

func (h *handlerTrazas) Handle(ctx context.Context, r slog.Record) error {
	if id := RequestIDDe(ctx); id != "" {
		r.AddAttrs(slog.String("request_id", id))
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.siguiente.Handle(ctx, r)
}

func (h *handlerTrazas) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	return &handlerTrazas{siguiente: h.siguiente.WithAttrs(attrs)}
}

// WithGroup anida los ids de la traza dentro del grupo, igual que el resto de
// los atributos. Los servicios loguean plano, así que no se usa.
func (h *handlerTrazas) WithGroup(nombre string) slog.Handler {
	if nombre == "" {
		return h
	}
	return &handlerTrazas{siguiente: h.siguiente.WithGroup(nombre)}
}

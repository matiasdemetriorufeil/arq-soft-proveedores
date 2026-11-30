package gateway

import (
	"encoding/json"
	"net/http"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/observabilidad"
)

// Códigos de error. NO_AUTORIZADO y NO_DISPONIBLE son los del contrato de la
// capacidad: el gateway los devuelve con la misma forma que proveedores-service
// para que el cliente vea un solo tipo de error, venga de donde venga.
// RUTA_NO_ENCONTRADA es propio del gateway: una ruta que no expone no es un
// producto inexistente, así que no puede reusar PRODUCTO_NO_ENCONTRADO.
const (
	CodigoNoAutorizado     = "NO_AUTORIZADO"
	CodigoNoDisponible     = "NO_DISPONIBLE"
	CodigoRutaNoEncontrada = "RUTA_NO_ENCONTRADA"
	// LIMITE_EXCEDIDO va con 429 y Retry-After (ADR-010). Es nuevo en el
	// contrato: el grupo de paneles solares tiene que esperar y reintentar.
	CodigoLimiteExcedido = "LIMITE_EXCEDIDO"
	// Los del login del frontend. PARAMETRO_INVALIDO es el mismo código que
	// usan los servicios para un cuerpo o parámetro mal formado.
	CodigoParametroInvalido     = "PARAMETRO_INVALIDO"
	CodigoCredencialesInvalidas = "CREDENCIALES_INVALIDAS"
	CodigoErrorInterno          = "ERROR_INTERNO"
)

const (
	tipoProblemaBase   = "https://github.com/matiasdemetriorufeil/arq-soft-proveedores/blob/main/docs/contracts/README.md#"
	contentTypeProblem = "application/problem+json"
	contentTypeJSON    = "application/json"
	// El nombre del header lo define el paquete compartido: es el mismo en los
	// cuatro servicios y no puede divergir en una copia local.
	headerRequestID    = observabilidad.HeaderRequestID
	headerAPIKey       = "X-API-Key"
)

// Problem es un error RFC 9457 (application/problem+json) con la extensión
// `code`, igual que el del servicio.
type Problem struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Detail    string `json:"detail"`
	Code      string `json:"code"`
	Instance  string `json:"instance,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

var titulos = map[string]string{
	CodigoNoAutorizado:          "No autorizado",
	CodigoNoDisponible:          "Servicio no disponible",
	CodigoRutaNoEncontrada:      "Ruta no encontrada",
	CodigoLimiteExcedido:        "Límite de tráfico excedido",
	CodigoParametroInvalido:     "Parámetro inválido",
	CodigoCredencialesInvalidas: "Credenciales inválidas",
	CodigoErrorInterno:          "Error interno",
}

func escribirProblema(w http.ResponseWriter, r *http.Request, status int, code, detail string) {
	p := Problem{
		Type:      tipoProblemaBase + code,
		Title:     titulos[code],
		Status:    status,
		Detail:    detail,
		Code:      code,
		Instance:  r.URL.Path,
		RequestID: requestIDDe(r.Context()),
	}
	w.Header().Set("Content-Type", contentTypeProblem)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

func escribirJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

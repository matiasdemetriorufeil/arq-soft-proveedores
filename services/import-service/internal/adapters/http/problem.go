package http

import (
	"encoding/json"
	"net/http"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/observabilidad"
)

// Códigos de error del ABM de catálogo. Los cuatro primeros son los mismos que
// usan los otros servicios, con el mismo significado; el resto son propios de
// esta API (docs/contracts/README.md).
const (
	CodigoParametroInvalido     = "PARAMETRO_INVALIDO"
	CodigoNoAutorizado          = "NO_AUTORIZADO"
	CodigoNoDisponible          = "NO_DISPONIBLE"
	CodigoProductoNoEncontrado  = "PRODUCTO_NO_ENCONTRADO"
	CodigoProveedorNoEncontrado = "PROVEEDOR_NO_ENCONTRADO"
	CodigoProveedorYaExiste     = "PROVEEDOR_YA_EXISTE"
	CodigoProveedorEnUso        = "PROVEEDOR_EN_USO"
	CodigoProveedorGestionado   = "PROVEEDOR_GESTIONADO"

	tipoProblemaBase   = "https://github.com/matiasdemetriorufeil/arq-soft-proveedores/blob/main/docs/contracts/README.md#"
	contentTypeProblem = "application/problem+json"
	contentTypeJSON    = "application/json"
	headerRequestID    = observabilidad.HeaderRequestID
	headerAPIKey       = "X-API-Key"
)

// Problem es un error RFC 9457 (application/problem+json) con la extensión
// `code`, igual que el de los otros servicios: quien consuma el ABM ve la misma
// forma de error que en el resto de la API (ADR-008).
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
	CodigoParametroInvalido:     "Parámetro inválido",
	CodigoNoAutorizado:          "No autorizado",
	CodigoNoDisponible:          "Servicio no disponible",
	CodigoProductoNoEncontrado:  "Producto no encontrado",
	CodigoProveedorNoEncontrado: "Proveedor no encontrado",
	CodigoProveedorYaExiste:     "El proveedor ya existe",
	CodigoProveedorEnUso:        "El nombre o el CUIT ya están en uso",
	CodigoProveedorGestionado:   "El catálogo de ese proveedor no se edita a mano",
}

func escribirProblema(w http.ResponseWriter, r *http.Request, status int, code, detail string) {
	p := Problem{
		Type:      tipoProblemaBase + code,
		Title:     titulos[code],
		Status:    status,
		Detail:    detail,
		Code:      code,
		Instance:  r.URL.Path,
		RequestID: observabilidad.RequestIDDe(r.Context()),
	}
	w.Header().Set("Content-Type", contentTypeProblem)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

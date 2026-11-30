package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/import-service/internal/catalogo"
)

const claveAPI = "clave-de-prueba"

// catalogoFalso devuelve lo que el test le pida: acá se prueba la traducción de
// errores de negocio a problem+json y el ruteo, no las reglas del ABM.
type catalogoFalso struct {
	res catalogo.Resultado
	p   catalogo.Proveedor
	err error
	// ultimo guarda con qué argumentos se llamó, para los casos de ruteo.
	ultimoCodigo string
	ultimoSKU    string
	ultimoAlta   catalogo.ProveedorNuevo
	llamadas     int
}

func (f *catalogoFalso) AltaProveedor(_ context.Context, p catalogo.ProveedorNuevo) (catalogo.Resultado, error) {
	f.llamadas++
	f.ultimoAlta = p
	return f.res, f.err
}

func (f *catalogoFalso) ModificarProveedor(_ context.Context, codigo, _, _ string) (catalogo.Resultado, error) {
	f.llamadas++
	f.ultimoCodigo = codigo
	return f.res, f.err
}

func (f *catalogoFalso) BajaProveedor(_ context.Context, codigo string) (catalogo.Resultado, error) {
	f.llamadas++
	f.ultimoCodigo = codigo
	return f.res, f.err
}

func (f *catalogoFalso) GuardarProducto(_ context.Context, codigo string, p catalogo.Producto) (catalogo.Resultado, error) {
	f.llamadas++
	f.ultimoCodigo, f.ultimoSKU = codigo, p.SKU
	return f.res, f.err
}

func (f *catalogoFalso) BajaProducto(_ context.Context, codigo, sku string) (catalogo.Resultado, error) {
	f.llamadas++
	f.ultimoCodigo, f.ultimoSKU = codigo, sku
	return f.res, f.err
}

func (f *catalogoFalso) Estado(_ context.Context, codigo string) (catalogo.Proveedor, error) {
	f.llamadas++
	f.ultimoCodigo = codigo
	return f.p, f.err
}

func (f *catalogoFalso) Estados(_ context.Context) ([]catalogo.Proveedor, error) {
	f.llamadas++
	return []catalogo.Proveedor{f.p}, f.err
}

func servidorConABM(abm ServicioCatalogo) http.Handler {
	return NuevoHandler(Config{
		Sincronizador: &sincFalso{},
		Salud:         saludFalsa{},
		Catalogo:      abm,
		APIKeys:       []string{claveAPI},
		Logger:        silencio,
	})
}

func pedirABM(t *testing.T, h http.Handler, metodo, ruta, cuerpo, apiKey string) *httptest.ResponseRecorder {
	t.Helper()
	var lector *strings.Reader
	if cuerpo != "" {
		lector = strings.NewReader(cuerpo)
	}
	var req *http.Request
	if lector != nil {
		req = httptest.NewRequest(metodo, ruta, lector)
	} else {
		req = httptest.NewRequest(metodo, ruta, nil)
	}
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func exigirProblema(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Errorf("status = %d, quiero %d (cuerpo: %s)", rec.Code, status, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != contentTypeProblem {
		t.Errorf("Content-Type = %q, quiero %q", ct, contentTypeProblem)
	}
	var p Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("el cuerpo no es un problem+json: %v", err)
	}
	if p.Code != code || p.Status != status {
		t.Errorf("problema = %+v, quiero code %q y status %d", p, code, status)
	}
	if p.Title == "" || p.Detail == "" {
		t.Errorf("el problema tiene que traer title y detail: %+v", p)
	}
}

// El ABM devuelve 202 y no 200: el cambio quedó guardado y el evento publicado,
// pero que se vea en el ranking depende de que el consumidor lo aplique.
func TestElABMDevuelve202ConElEventoYLaSecuencia(t *testing.T) {
	abm := &catalogoFalso{res: catalogo.Resultado{
		Proveedor: catalogo.Proveedor{ID: 1000, Codigo: "andes"},
		EventoID:  "evt-1", Secuencia: 3, Publicado: true,
	}}
	h := servidorConABM(abm)

	rec := pedirABM(t, h, http.MethodPost, "/api/v1/catalogo/proveedores",
		`{"codigo":"andes","nombre":"Andes","cuit":"30-1"}`, claveAPI)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d (cuerpo: %s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/catalogo/proveedores/andes" {
		t.Errorf("Location = %q", loc)
	}
	var res catalogo.Resultado
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.EventoID != "evt-1" || res.Secuencia != 3 || !res.Publicado {
		t.Errorf("resultado = %+v", res)
	}
	if abm.ultimoAlta.Codigo != "andes" {
		t.Errorf("el alta llegó con %+v", abm.ultimoAlta)
	}
}

// El SKU de la ruta manda sobre el del cuerpo: así el PUT es idempotente sobre
// esa URL y no se puede crear un producto distinto del que dice la dirección.
func TestElSKUDeLaRutaGanaAlDelCuerpo(t *testing.T) {
	abm := &catalogoFalso{}
	h := servidorConABM(abm)

	rec := pedirABM(t, h, http.MethodPut, "/api/v1/catalogo/proveedores/andes/productos/PAN-1",
		`{"sku":"OTRO","nombre":"Panel","categoria":"paneles","precio_unitario":100}`, claveAPI)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d (cuerpo: %s)", rec.Code, rec.Body.String())
	}
	if abm.ultimoCodigo != "andes" || abm.ultimoSKU != "PAN-1" {
		t.Errorf("llegó codigo=%q sku=%q", abm.ultimoCodigo, abm.ultimoSKU)
	}
}

func TestRuteoDelABM(t *testing.T) {
	casos := map[string]struct {
		metodo, ruta, cuerpo string
		codigo, sku          string
	}{
		"baja de proveedor": {http.MethodDelete, "/api/v1/catalogo/proveedores/andes", "", "andes", ""},
		"modificación":      {http.MethodPut, "/api/v1/catalogo/proveedores/andes", `{"nombre":"Otro"}`, "andes", ""},
		"baja de producto":  {http.MethodDelete, "/api/v1/catalogo/proveedores/andes/productos/PAN-1", "", "andes", "PAN-1"},
		"ver":               {http.MethodGet, "/api/v1/catalogo/proveedores/andes", "", "andes", ""},
	}
	for nombre, c := range casos {
		t.Run(nombre, func(t *testing.T) {
			abm := &catalogoFalso{}
			rec := pedirABM(t, servidorConABM(abm), c.metodo, c.ruta, c.cuerpo, claveAPI)
			if rec.Code >= 400 {
				t.Fatalf("status = %d (cuerpo: %s)", rec.Code, rec.Body.String())
			}
			if abm.ultimoCodigo != c.codigo || abm.ultimoSKU != c.sku {
				t.Errorf("llegó codigo=%q sku=%q, quiero %q / %q", abm.ultimoCodigo, abm.ultimoSKU, c.codigo, c.sku)
			}
		})
	}
}

func TestLosErroresDelABMSeTraducen(t *testing.T) {
	casos := map[string]struct {
		err    error
		status int
		code   string
	}{
		"parámetro inválido":  {catalogo.ErrParametroInvalido, http.StatusBadRequest, CodigoParametroInvalido},
		"proveedor no existe": {catalogo.ErrNoEncontrado, http.StatusNotFound, CodigoProveedorNoEncontrado},
		"no ofrece el SKU":    {catalogo.ErrProductoNoOfrecido, http.StatusNotFound, CodigoProductoNoEncontrado},
		"ya existe":           {catalogo.ErrYaExiste, http.StatusConflict, CodigoProveedorYaExiste},
		"nombre en uso":       {catalogo.ErrEnUso, http.StatusConflict, CodigoProveedorEnUso},
		"gestionado por otro": {catalogo.ErrGestionado, http.StatusConflict, CodigoProveedorGestionado},
		"mongo caído":         {errors.New("mongo caído"), http.StatusServiceUnavailable, CodigoNoDisponible},
	}
	for nombre, c := range casos {
		t.Run(nombre, func(t *testing.T) {
			h := servidorConABM(&catalogoFalso{err: c.err})
			rec := pedirABM(t, h, http.MethodDelete, "/api/v1/catalogo/proveedores/andes", "", claveAPI)
			exigirProblema(t, rec, c.status, c.code)
		})
	}
}

func TestUnCuerpoQueNoEsJSONNoLlegaAlServicio(t *testing.T) {
	abm := &catalogoFalso{}
	rec := pedirABM(t, servidorConABM(abm), http.MethodPost, "/api/v1/catalogo/proveedores", `{`, claveAPI)
	exigirProblema(t, rec, http.StatusBadRequest, CodigoParametroInvalido)
	if abm.llamadas != 0 {
		t.Errorf("el servicio se llamó %d veces con un cuerpo roto", abm.llamadas)
	}
}

func TestElABMExigeAPIKey(t *testing.T) {
	abm := &catalogoFalso{}
	h := servidorConABM(abm)
	for _, caso := range []struct{ metodo, ruta, cuerpo string }{
		{http.MethodGet, "/api/v1/catalogo/proveedores", ""},
		{http.MethodPost, "/api/v1/catalogo/proveedores", `{"codigo":"x","nombre":"X","cuit":"30-x"}`},
		{http.MethodPut, "/api/v1/catalogo/proveedores/andes", `{"nombre":"X"}`},
		{http.MethodDelete, "/api/v1/catalogo/proveedores/andes", ""},
		{http.MethodPut, "/api/v1/catalogo/proveedores/andes/productos/PAN-1", `{}`},
		{http.MethodDelete, "/api/v1/catalogo/proveedores/andes/productos/PAN-1", ""},
	} {
		t.Run(caso.metodo+" "+caso.ruta, func(t *testing.T) {
			exigirProblema(t, pedirABM(t, h, caso.metodo, caso.ruta, caso.cuerpo, ""),
				http.StatusUnauthorized, CodigoNoAutorizado)
		})
	}
	// Con una clave que no está en la lista tampoco.
	exigirProblema(t, pedirABM(t, h, http.MethodDelete, "/api/v1/catalogo/proveedores/andes", "", "otra"),
		http.StatusUnauthorized, CodigoNoAutorizado)
	if abm.llamadas != 0 {
		t.Errorf("el servicio se llamó %d veces sin clave válida", abm.llamadas)
	}
}

// Sin ABM configurado las rutas no existen, y las de operación siguen andando.
func TestSinABMLasRutasNoSeRegistran(t *testing.T) {
	h := NuevoHandler(Config{Sincronizador: &sincFalso{}, Salud: saludFalsa{}, Logger: silencio})

	rec := pedirABM(t, h, http.MethodGet, "/api/v1/catalogo/proveedores", "", claveAPI)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, quiero 404", rec.Code)
	}
	if rec := pedirABM(t, h, http.MethodGet, "/healthz", "", ""); rec.Code != http.StatusOK {
		t.Errorf("healthz = %d", rec.Code)
	}
}

// El id de correlación vuelve en la respuesta y en el cuerpo del problema: es
// con lo que se busca el ABM en los logs de los cuatro servicios (ADR-011).
func TestElABMDevuelveElRequestID(t *testing.T) {
	h := servidorConABM(&catalogoFalso{err: catalogo.ErrNoEncontrado})
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/catalogo/proveedores/andes", nil)
	req.Header.Set("X-API-Key", claveAPI)
	req.Header.Set(headerRequestID, "req-abm-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get(headerRequestID); got != "req-abm-1" {
		t.Errorf("header = %q", got)
	}
	var p Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.RequestID != "req-abm-1" {
		t.Errorf("request_id del problema = %q", p.RequestID)
	}
}

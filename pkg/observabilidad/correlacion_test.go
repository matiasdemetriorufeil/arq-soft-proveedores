package observabilidad

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestConRequestIDYRequestIDDe(t *testing.T) {
	ctx := ConRequestID(context.Background(), "req-abc")
	if got := RequestIDDe(ctx); got != "req-abc" {
		t.Errorf("RequestIDDe = %q, quiero req-abc", got)
	}
	if got := RequestIDDe(context.Background()); got != "" {
		t.Errorf("sin id en el contexto, RequestIDDe = %q, quiero vacío", got)
	}
}

// Un id vacío no se guarda: si se guardara, un ConRequestID(ctx, "") de un
// servicio intermedio borraría el id que ya venía propagado.
func TestConRequestIDNoGuardaElVacio(t *testing.T) {
	ctx := ConRequestID(ConRequestID(context.Background(), "req-abc"), "")
	if got := RequestIDDe(ctx); got != "req-abc" {
		t.Errorf("RequestIDDe = %q, quiero que siga siendo req-abc", got)
	}
}

func TestNuevoRequestIDSon32Hex(t *testing.T) {
	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	vistos := map[string]bool{}
	for range 1000 {
		id := NuevoRequestID()
		if !hex32.MatchString(id) {
			t.Fatalf("id = %q, quiero 32 hex", id)
		}
		if vistos[id] {
			t.Fatalf("id repetido: %s", id)
		}
		vistos[id] = true
	}
}

func TestRequestIDValido(t *testing.T) {
	casos := map[string]struct {
		id     string
		quiero bool
	}{
		"normal":             {"abc-123", true},
		"hexadecimal":        {NuevoRequestID(), true},
		"en el límite":       {strings.Repeat("a", MaxLongitudRequestID), true},
		"vacío":              {"", false},
		"pasado el límite":   {strings.Repeat("a", MaxLongitudRequestID+1), false},
		"con espacios":       {"con espacios", false},
		"con salto de línea": {"abc\ndef", false},
		"con tabulación":     {"abc\tdef", false},
		"no ASCII":           {"reqñ", false},
		"de control":         {"abc\x00", false},
	}
	for nombre, c := range casos {
		t.Run(nombre, func(t *testing.T) {
			if got := RequestIDValido(c.id); got != c.quiero {
				t.Errorf("RequestIDValido(%q) = %v, quiero %v", c.id, got, c.quiero)
			}
		})
	}
}

// transporteEspia registra con qué header salió la request.
type transporteEspia struct{ recibido string }

func (t *transporteEspia) RoundTrip(r *http.Request) (*http.Response, error) {
	t.recibido = r.Header.Get(HeaderRequestID)
	return httptest.NewRecorder().Result(), nil
}

func TestTransporteConRequestIDLoAgregaDesdeElContexto(t *testing.T) {
	espia := &transporteEspia{}
	req := httptest.NewRequest(http.MethodGet, "http://ejemplo/x", nil).
		WithContext(ConRequestID(context.Background(), "req-abc"))

	if _, err := TransporteConRequestID(espia).RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if espia.recibido != "req-abc" {
		t.Errorf("header saliente = %q, quiero req-abc", espia.recibido)
	}
	// RoundTrip no puede modificar la request que recibe.
	if got := req.Header.Get(HeaderRequestID); got != "" {
		t.Errorf("la request original quedó modificada: %q", got)
	}
}

func TestTransporteConRequestIDRespetaElHeaderQueYaVino(t *testing.T) {
	espia := &transporteEspia{}
	req := httptest.NewRequest(http.MethodGet, "http://ejemplo/x", nil).
		WithContext(ConRequestID(context.Background(), "req-del-contexto"))
	req.Header.Set(HeaderRequestID, "req-a-mano")

	if _, err := TransporteConRequestID(espia).RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if espia.recibido != "req-a-mano" {
		t.Errorf("header saliente = %q, quiero req-a-mano", espia.recibido)
	}
}

func TestTransporteConRequestIDSinIdNoAgregaNada(t *testing.T) {
	espia := &transporteEspia{}
	req := httptest.NewRequest(http.MethodGet, "http://ejemplo/x", nil)

	if _, err := TransporteConRequestID(espia).RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if espia.recibido != "" {
		t.Errorf("header saliente = %q, quiero vacío", espia.recibido)
	}
}

// Sin transporte explícito usa el default, que es lo que esperan los clientes
// que solo quieren envolverlo.
func TestTransporteConRequestIDNilUsaElDefault(t *testing.T) {
	tr, ok := TransporteConRequestID(nil).(*transporteConRequestID)
	if !ok {
		t.Fatal("no devolvió el transporte envuelto")
	}
	if tr.siguiente != http.DefaultTransport {
		t.Errorf("siguiente = %v, quiero http.DefaultTransport", tr.siguiente)
	}
}

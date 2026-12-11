package catalogo_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/mensajeria"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/observabilidad"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/import-service/internal/catalogo"
)

// almacenFalso guarda los cambios en memoria, con la misma regla que el
// almacén real: el estado de un proveedor es su cambio de mayor secuencia.
type almacenFalso struct {
	cambios []catalogo.Cambio
	err     error
	// errGuardar hace fallar solo la escritura.
	errGuardar error
}

func (a *almacenFalso) UltimoCambio(_ context.Context, codigo string) (catalogo.Cambio, bool, error) {
	if a.err != nil {
		return catalogo.Cambio{}, false, a.err
	}
	var ultimo catalogo.Cambio
	hay := false
	for _, c := range a.cambios {
		if c.Proveedor.Codigo == codigo && (!hay || c.Proveedor.Secuencia > ultimo.Proveedor.Secuencia) {
			ultimo, hay = c, true
		}
	}
	return ultimo, hay, nil
}

func (a *almacenFalso) Estados(_ context.Context) ([]catalogo.Proveedor, error) {
	if a.err != nil {
		return nil, a.err
	}
	porCodigo := map[string]catalogo.Proveedor{}
	for _, c := range a.cambios {
		if p, hay := porCodigo[c.Proveedor.Codigo]; !hay || c.Proveedor.Secuencia > p.Secuencia {
			porCodigo[c.Proveedor.Codigo] = c.Proveedor
		}
	}
	out := make([]catalogo.Proveedor, 0, len(porCodigo))
	for _, p := range porCodigo {
		out = append(out, p)
	}
	return out, nil
}

func (a *almacenFalso) ProximoProveedorID(_ context.Context) (int64, error) {
	if a.err != nil {
		return 0, a.err
	}
	mayor := catalogo.IDBaseABM - 1
	for _, c := range a.cambios {
		if c.Proveedor.ID > mayor {
			mayor = c.Proveedor.ID
		}
	}
	return mayor + 1, nil
}

func (a *almacenFalso) Guardar(_ context.Context, c catalogo.Cambio) error {
	if a.errGuardar != nil {
		return a.errGuardar
	}
	a.cambios = append(a.cambios, c)
	return nil
}

func (a *almacenFalso) Pendientes(_ context.Context, limite int) ([]catalogo.Cambio, error) {
	if a.err != nil {
		return nil, a.err
	}
	var out []catalogo.Cambio
	for _, c := range a.cambios {
		if c.Evento != nil && !c.Evento.Publicado && len(out) < limite {
			out = append(out, c)
		}
	}
	return out, nil
}

func (a *almacenFalso) MarcarPublicado(_ context.Context, id string, en time.Time) error {
	for i := range a.cambios {
		if a.cambios[i].ID == id && a.cambios[i].Evento != nil {
			a.cambios[i].Evento.Publicado = true
			a.cambios[i].Evento.PublicadoEn = en
			return nil
		}
	}
	return errors.New("no encontrado")
}

type publicadorFalso struct {
	sobres []mensajeria.Sobre
	claves []string
	err    error
}

func (p *publicadorFalso) Publicar(_ context.Context, clave string, s mensajeria.Sobre) error {
	if p.err != nil {
		return p.err
	}
	p.sobres = append(p.sobres, s)
	p.claves = append(p.claves, clave)
	return nil
}

// publicadorQueCuelga simula el broker caído: el publicador real espera la
// confirmación hasta su propio timeout, que es más largo que el del gateway.
type publicadorQueCuelga struct{}

func (publicadorQueCuelga) Publicar(ctx context.Context, _ string, _ mensajeria.Sobre) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return nil
	}
}

func armar() (*catalogo.Servicio, *almacenFalso, *publicadorFalso) {
	a, p := &almacenFalso{}, &publicadorFalso{}
	svc := catalogo.NuevoServicio(catalogo.Config{
		Almacen:     a,
		Publicador:  p,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Gestionados: []string{"fav"},
	})
	return svc, a, p
}

// datos lee el payload del último evento publicado.
func datos(t *testing.T, p *publicadorFalso) mensajeria.ListaPreciosActualizada {
	t.Helper()
	if len(p.sobres) == 0 {
		t.Fatal("no se publicó ningún evento")
	}
	return leerDatos(t, p.sobres[len(p.sobres)-1])
}

func leerDatos(t *testing.T, s mensajeria.Sobre) mensajeria.ListaPreciosActualizada {
	t.Helper()
	var d mensajeria.ListaPreciosActualizada
	if err := jsonUnmarshal(s.Datos, &d); err != nil {
		t.Fatalf("datos del sobre ilegibles: %v", err)
	}
	return d
}

func productoDemo(sku string, precio float64) catalogo.Producto {
	return catalogo.Producto{
		SKU: sku, Nombre: "Panel " + sku, Categoria: "paneles",
		PrecioUnitario: precio, StockDisponible: 10,
	}
}

func alta(t *testing.T, svc *catalogo.Servicio, codigo string, productos ...catalogo.Producto) catalogo.Resultado {
	t.Helper()
	res, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		Codigo: codigo, Nombre: "Proveedor " + codigo, CUIT: "30-" + codigo, Productos: productos,
	})
	if err != nil {
		t.Fatalf("alta de %s: %v", codigo, err)
	}
	return res
}

// --- alta ---------------------------------------------------------------------

func TestAltaPublicaElEventoConProveedorYOfertas(t *testing.T) {
	svc, _, pub := armar()

	res := alta(t, svc, "andes", productoDemo("PAN-1", 100))

	if res.Secuencia != 1 || !res.Publicado || res.EventoID == "" {
		t.Fatalf("resultado = %+v", res)
	}
	if res.Proveedor.ID != catalogo.IDBaseABM {
		t.Errorf("id = %d, quiero %d: los del seed van del 1 al 11", res.Proveedor.ID, catalogo.IDBaseABM)
	}
	if len(pub.claves) != 1 || pub.claves[0] != mensajeria.ClaveListaPrecios {
		t.Errorf("clave de ruteo = %v", pub.claves)
	}

	d := datos(t, pub)
	if d.Motivo != mensajeria.MotivoABM {
		t.Errorf("motivo = %q, quiero %q", d.Motivo, mensajeria.MotivoABM)
	}
	// El nombre y el CUIT viajan para que el consumidor pueda dar de alta la
	// fila del proveedor, que antes solo entraba por las migraciones.
	if d.Proveedor.Nombre == "" || d.Proveedor.CUIT == "" {
		t.Errorf("proveedor del evento = %+v", d.Proveedor)
	}
	if len(d.Productos) != 1 || len(d.Ofertas) != 1 || d.Ofertas[0].PrecioUnitario != 100 {
		t.Errorf("productos = %+v, ofertas = %+v", d.Productos, d.Ofertas)
	}
	// Un alta es un delta, no el catálogo entero: si fuera completa borraría
	// las ofertas de los demás proveedores de esos SKU.
	if d.Completa {
		t.Error("el alta no tiene que venir marcada como completa")
	}
	if d.Productos[0].Unidad != "unidad" {
		t.Errorf("unidad = %q, quiero el default de la columna", d.Productos[0].Unidad)
	}
}

func TestAltaRepetidaEsConflicto(t *testing.T) {
	svc, _, _ := armar()
	alta(t, svc, "andes")

	_, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		Codigo: "andes", Nombre: "Otro", CUIT: "30-otro",
	})
	if !errors.Is(err, catalogo.ErrYaExiste) {
		t.Fatalf("err = %v, quiero ErrYaExiste", err)
	}
}

// El nombre y el CUIT son UNIQUE en proveedores-service: si no se chequearan
// acá, el evento se publicaría y la transacción del consumidor fallaría, con el
// cambio terminando en la DLQ después de que el cliente ya recibió un 202.
func TestAltaConNombreOCuitEnUsoEsConflicto(t *testing.T) {
	svc, _, pub := armar()
	alta(t, svc, "andes")
	publicadosAntes := len(pub.sobres)

	casos := map[string]catalogo.ProveedorNuevo{
		"mismo nombre":               {Codigo: "otro", Nombre: "Proveedor andes", CUIT: "30-distinto"},
		"mismo nombre con otra caja": {Codigo: "otro", Nombre: "PROVEEDOR ANDES", CUIT: "30-distinto"},
		"mismo cuit":                 {Codigo: "otro", Nombre: "Distinto", CUIT: "30-andes"},
	}
	for nombre, c := range casos {
		t.Run(nombre, func(t *testing.T) {
			if _, err := svc.AltaProveedor(context.Background(), c); !errors.Is(err, catalogo.ErrEnUso) {
				t.Errorf("err = %v, quiero ErrEnUso", err)
			}
		})
	}
	if len(pub.sobres) != publicadosAntes {
		t.Error("un alta rechazada no puede publicar ningún evento")
	}
}

func TestAltaConIDExplicitoDeclaraUnProveedorDelSeed(t *testing.T) {
	svc, _, pub := armar()

	res, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		ID: 1, Codigo: "andes-solar", Nombre: "Andes Solar SRL", CUIT: "30-71234567-9",
		Productos: []catalogo.Producto{productoDemo("PAN-450W-MONO", 95)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Proveedor.ID != 1 {
		t.Errorf("id = %d, quiero 1", res.Proveedor.ID)
	}
	if d := datos(t, pub); d.Proveedor.ID != 1 {
		t.Errorf("id en el evento = %d", d.Proveedor.ID)
	}
}

// El alta sin CUIT solo vale adoptando: para un proveedor nuevo el CUIT es
// obligatorio, porque en PostgreSQL es UNIQUE y NOT NULL.
func TestAltaSinCuitSoloValeConIDExplicito(t *testing.T) {
	svc, _, _ := armar()

	_, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		Codigo: "sin-cuit", Nombre: "Sin CUIT SRL",
	})
	if !errors.Is(err, catalogo.ErrParametroInvalido) {
		t.Errorf("proveedor nuevo sin CUIT: err = %v, quiero ErrParametroInvalido", err)
	}

	// Con id explícito se está adoptando uno que ya existe: su CUIT ya está en
	// PostgreSQL y el upsert del consumidor no lo pisa con vacío.
	res, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		ID: 3, Codigo: "prov-3", Nombre: "Cordoba Energia SA",
	})
	if err != nil {
		t.Fatalf("adopción sin CUIT: %v", err)
	}
	if res.Proveedor.CUIT != "" {
		t.Errorf("cuit = %q, quiero vacío para que el consumidor conserve el suyo", res.Proveedor.CUIT)
	}
}

// Varios proveedores del catálogo original se adoptan sin CUIT, así que el
// chequeo de unicidad no puede tratar el vacío como un valor: si lo hiciera,
// solo se podría adoptar uno y el segundo chocaría contra el primero.
func TestSePuedenAdoptarVariosProveedoresDelSeedSinCuit(t *testing.T) {
	svc, _, _ := armar()

	if _, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		ID: 3, Codigo: "prov-3", Nombre: "Cordoba Energia SA",
	}); err != nil {
		t.Fatalf("primera adopción: %v", err)
	}
	if _, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		ID: 6, Codigo: "prov-6", Nombre: "Fotovoltaica Pampeana SRL",
	}); err != nil {
		t.Fatalf("segunda adopción: %v", err)
	}
	if _, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		ID: 2, Codigo: "prov-2", Nombre: "Bornes y Cables SA",
	}); err != nil {
		t.Fatalf("tercera adopción: %v", err)
	}

	// Pero un CUIT de verdad repetido sigue siendo conflicto.
	if _, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		Codigo: "otro", Nombre: "Otro SRL", CUIT: "30-11111111-1",
	}); err != nil {
		t.Fatal(err)
	}
	_, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		Codigo: "clon", Nombre: "Clon SRL", CUIT: "30-11111111-1",
	})
	if !errors.Is(err, catalogo.ErrEnUso) {
		t.Errorf("CUIT repetido: err = %v, quiero ErrEnUso", err)
	}
}

// La baja completa borra el proveedor y sus ofertas de PostgreSQL, así que para
// uno adoptado del catálogo original destruiría datos que el ABM no declaró y no
// puede reponer.
func TestBajaDeProveedorAdoptadoDelSeedSeRechaza(t *testing.T) {
	svc, _, pub := armar()

	if _, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		ID: 3, Codigo: "prov-3", Nombre: "Cordoba Energia SA",
	}); err != nil {
		t.Fatal(err)
	}
	publicadosAntes := len(pub.sobres)

	_, err := svc.BajaProveedor(context.Background(), "prov-3")
	if !errors.Is(err, catalogo.ErrGestionado) {
		t.Fatalf("err = %v, quiero ErrGestionado", err)
	}
	if len(pub.sobres) != publicadosAntes {
		t.Error("se publicó un evento de baja: el rechazo tiene que pasar antes de publicar")
	}

	// Un proveedor que el ABM creó sí se puede dar de baja.
	if _, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		Codigo: "propio", Nombre: "Propio SRL", CUIT: "30-99999999-9",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BajaProveedor(context.Background(), "propio"); err != nil {
		t.Errorf("baja de un proveedor propio: %v", err)
	}
}

func TestAltaValidaLoQueElConsumidorRechazaria(t *testing.T) {
	svc, _, pub := armar()
	casos := map[string]catalogo.ProveedorNuevo{
		"sin código":          {Nombre: "X", CUIT: "30-x"},
		"sin nombre":          {Codigo: "x", CUIT: "30-x"},
		"sin cuit":            {Codigo: "x", Nombre: "X"},
		"id negativo":         {ID: -1, Codigo: "x", Nombre: "X", CUIT: "30-x"},
		"producto sin sku":    {Codigo: "x", Nombre: "X", CUIT: "30-x", Productos: []catalogo.Producto{{Nombre: "N", Categoria: "c"}}},
		"producto sin nombre": {Codigo: "x", Nombre: "X", CUIT: "30-x", Productos: []catalogo.Producto{{SKU: "S", Categoria: "c"}}},
		"producto sin rubro":  {Codigo: "x", Nombre: "X", CUIT: "30-x", Productos: []catalogo.Producto{{SKU: "S", Nombre: "N"}}},
		"precio negativo":     {Codigo: "x", Nombre: "X", CUIT: "30-x", Productos: []catalogo.Producto{{SKU: "S", Nombre: "N", Categoria: "c", PrecioUnitario: -1}}},
		"descuento de más":    {Codigo: "x", Nombre: "X", CUIT: "30-x", Productos: []catalogo.Producto{{SKU: "S", Nombre: "N", Categoria: "c", DescuentoPct: 101}}},
		"stock negativo":      {Codigo: "x", Nombre: "X", CUIT: "30-x", Productos: []catalogo.Producto{{SKU: "S", Nombre: "N", Categoria: "c", StockDisponible: -1}}},
		"el mismo SKU dos veces": {Codigo: "x", Nombre: "X", CUIT: "30-x", Productos: []catalogo.Producto{
			{SKU: "S", Nombre: "N", Categoria: "c"}, {SKU: "S", Nombre: "N", Categoria: "c"},
		}},
	}
	for nombre, c := range casos {
		t.Run(nombre, func(t *testing.T) {
			if _, err := svc.AltaProveedor(context.Background(), c); !errors.Is(err, catalogo.ErrParametroInvalido) {
				t.Errorf("err = %v, quiero ErrParametroInvalido", err)
			}
		})
	}
	if len(pub.sobres) != 0 {
		t.Error("nada de esto tenía que publicar un evento")
	}
}

// --- productos ----------------------------------------------------------------

func TestGuardarProductoEsIdempotenteYActualizaElPrecio(t *testing.T) {
	svc, _, pub := armar()
	alta(t, svc, "andes", productoDemo("PAN-1", 100))

	res, err := svc.GuardarProducto(context.Background(), "andes", productoDemo("PAN-1", 80))
	if err != nil {
		t.Fatal(err)
	}
	if res.Secuencia != 2 {
		t.Errorf("secuencia = %d, quiero 2", res.Secuencia)
	}
	if len(res.Proveedor.Productos) != 1 {
		t.Fatalf("el catálogo tendría que seguir con un producto: %+v", res.Proveedor.Productos)
	}
	if res.Proveedor.Productos[0].PrecioUnitario != 80 {
		t.Errorf("precio = %v, quiero 80", res.Proveedor.Productos[0].PrecioUnitario)
	}
	if d := datos(t, pub); len(d.Ofertas) != 1 || d.Ofertas[0].PrecioUnitario != 80 {
		t.Errorf("ofertas del evento = %+v", d.Ofertas)
	}
}

func TestGuardarProductoNuevoSeSumaAlCatalogo(t *testing.T) {
	svc, _, _ := armar()
	alta(t, svc, "andes", productoDemo("PAN-1", 100))

	res, err := svc.GuardarProducto(context.Background(), "andes", productoDemo("PAN-2", 50))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Proveedor.Productos) != 2 {
		t.Errorf("productos = %+v", res.Proveedor.Productos)
	}
}

// La baja pide limpiar los productos que queden sin ofertas: eso es lo que hace
// que desaparezca del ranking y del índice en vez de quedar sin precio. Quién
// decide es el consumidor, porque "sin ofertas" depende de los demás.
func TestBajaDeProductoPideLimpiarLosQueQuedanSinOfertas(t *testing.T) {
	svc, _, pub := armar()
	alta(t, svc, "andes", productoDemo("PAN-1", 100), productoDemo("PAN-2", 50))

	res, err := svc.BajaProducto(context.Background(), "andes", "PAN-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Proveedor.Productos) != 1 || res.Proveedor.Productos[0].SKU != "PAN-2" {
		t.Errorf("catálogo = %+v", res.Proveedor.Productos)
	}

	d := datos(t, pub)
	if len(d.Bajas) != 1 || d.Bajas[0] != "PAN-1" {
		t.Errorf("bajas = %v", d.Bajas)
	}
	if !d.BorrarProductosSinOfertas {
		t.Error("la baja del ABM tiene que pedir la limpieza de los productos sin ofertas")
	}
	if d.Completa {
		t.Error("una baja de un producto no es el catálogo entero")
	}
}

func TestBajaDeUnProductoQueNoOfreceEs404(t *testing.T) {
	svc, _, _ := armar()
	alta(t, svc, "andes", productoDemo("PAN-1", 100))

	if _, err := svc.BajaProducto(context.Background(), "andes", "NO-TENGO"); !errors.Is(err, catalogo.ErrProductoNoOfrecido) {
		t.Fatalf("err = %v, quiero ErrProductoNoOfrecido", err)
	}
}

// --- modificación y baja del proveedor ----------------------------------------

func TestModificarProveedorNoTocaElCatalogo(t *testing.T) {
	svc, _, pub := armar()
	alta(t, svc, "andes", productoDemo("PAN-1", 100))

	res, err := svc.ModificarProveedor(context.Background(), "andes", "Andes Solar SRL", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Proveedor.Nombre != "Andes Solar SRL" {
		t.Errorf("nombre = %q", res.Proveedor.Nombre)
	}
	if res.Proveedor.CUIT != "30-andes" {
		t.Errorf("cuit = %q: sin valor nuevo tenía que quedar el que estaba", res.Proveedor.CUIT)
	}
	if len(res.Proveedor.Productos) != 1 {
		t.Errorf("el catálogo no se toca en una modificación del proveedor: %+v", res.Proveedor.Productos)
	}
	if d := datos(t, pub); len(d.Ofertas) != 0 {
		t.Errorf("el evento no tiene que traer ofertas: %+v", d.Ofertas)
	}
}

func TestModificarSinCambiosNadaEsUnError(t *testing.T) {
	svc, _, _ := armar()
	alta(t, svc, "andes")

	if _, err := svc.ModificarProveedor(context.Background(), "andes", "", ""); !errors.Is(err, catalogo.ErrParametroInvalido) {
		t.Fatalf("err = %v, quiero ErrParametroInvalido", err)
	}
}

func TestBajaDeProveedorRetiraTodoElCatalogo(t *testing.T) {
	svc, _, pub := armar()
	alta(t, svc, "andes", productoDemo("PAN-1", 100))

	res, err := svc.BajaProveedor(context.Background(), "andes")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Proveedor.Baja || len(res.Proveedor.Productos) != 0 {
		t.Errorf("estado = %+v", res.Proveedor)
	}

	d := datos(t, pub)
	// Completa sin ofertas es lo que borra el catálogo entero del proveedor.
	if !d.Completa || len(d.Ofertas) != 0 || !d.ProveedorBaja || !d.BorrarProductosSinOfertas {
		t.Errorf("evento = %+v", d)
	}

	// Después de la baja el proveedor no existe para el ABM.
	if _, err := svc.Estado(context.Background(), "andes"); !errors.Is(err, catalogo.ErrNoEncontrado) {
		t.Errorf("err = %v, quiero ErrNoEncontrado", err)
	}
	if _, err := svc.BajaProducto(context.Background(), "andes", "PAN-1"); !errors.Is(err, catalogo.ErrNoEncontrado) {
		t.Errorf("err = %v, quiero ErrNoEncontrado", err)
	}
}

// Un alta después de una baja reusa el id: así el proveedor vuelve con la misma
// identidad y las secuencias siguen creciendo.
func TestAltaDespuesDeUnaBajaReusaElIDYSigueLaSecuencia(t *testing.T) {
	svc, _, _ := armar()
	alta(t, svc, "andes")
	if _, err := svc.BajaProveedor(context.Background(), "andes"); err != nil {
		t.Fatal(err)
	}

	res := alta(t, svc, "andes")
	if res.Proveedor.ID != catalogo.IDBaseABM {
		t.Errorf("id = %d, quiero %d", res.Proveedor.ID, catalogo.IDBaseABM)
	}
	if res.Secuencia != 3 {
		t.Errorf("secuencia = %d, quiero 3: la secuencia de un proveedor nunca retrocede", res.Secuencia)
	}
}

// --- proveedores gestionados por otro -----------------------------------------

func TestElCatalogoDeFAVNoSeEditaAMano(t *testing.T) {
	svc, _, pub := armar()
	ctx := context.Background()
	casos := map[string]func() error{
		"alta": func() error {
			_, err := svc.AltaProveedor(ctx, catalogo.ProveedorNuevo{Codigo: "fav", Nombre: "FAV", CUIT: "30-fav"})
			return err
		},
		"modificar": func() error { _, err := svc.ModificarProveedor(ctx, "FAV", "Otro", ""); return err },
		"baja":      func() error { _, err := svc.BajaProveedor(ctx, "fav"); return err },
		"producto":  func() error { _, err := svc.GuardarProducto(ctx, "fav", productoDemo("FAV-1", 10)); return err },
		"baja de producto": func() error {
			_, err := svc.BajaProducto(ctx, "fav", "FAV-1")
			return err
		},
	}
	for nombre, caso := range casos {
		t.Run(nombre, func(t *testing.T) {
			if err := caso(); !errors.Is(err, catalogo.ErrGestionado) {
				t.Errorf("err = %v, quiero ErrGestionado", err)
			}
		})
	}
	if len(pub.sobres) != 0 {
		t.Error("ningún intento sobre FAV tenía que publicar un evento")
	}
}

// --- outbox -------------------------------------------------------------------

// Sin broker la operación igual queda hecha: el evento espera en el outbox y lo
// publica el ciclo de fondo. La respuesta lo dice con Publicado en false.
func TestSinBrokerElCambioQuedaEnElOutbox(t *testing.T) {
	svc, alm, pub := armar()
	pub.err = errors.New("rabbitmq caído")

	res, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		Codigo: "andes", Nombre: "Andes", CUIT: "30-andes",
	})
	if err != nil {
		t.Fatalf("el alta no tiene que fallar porque el broker no esté: %v", err)
	}
	if res.Publicado {
		t.Error("Publicado = true sin broker")
	}
	pendientes, _ := alm.Pendientes(context.Background(), 10)
	if len(pendientes) != 1 {
		t.Fatalf("pendientes = %d, quiero 1", len(pendientes))
	}

	// Vuelve el broker: el ciclo de fondo lo publica.
	pub.err = nil
	n, err := svc.PublicarPendientes(context.Background(), 10)
	if err != nil || n != 1 {
		t.Fatalf("publicados = %d, err = %v", n, err)
	}
	if pendientes, _ := alm.Pendientes(context.Background(), 10); len(pendientes) != 0 {
		t.Errorf("quedaron %d pendientes", len(pendientes))
	}
}

// Con el broker caído, publicar tarda lo que tarde su confirmación. La
// operación no puede esperarlo: el gateway cortaría la request con un 504 por
// un cambio que ya está guardado. El intento va acotado y la respuesta sale con
// publicado:false.
func TestUnBrokerQueNoRespondeNoDemoraLaRespuesta(t *testing.T) {
	a := &almacenFalso{}
	lento := &publicadorQueCuelga{}
	svc := catalogo.NuevoServicio(catalogo.Config{
		Almacen: a, Publicador: lento,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	inicio := time.Now()
	res, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		Codigo: "andes", Nombre: "Andes", CUIT: "30-andes",
	})
	tardo := time.Since(inicio)

	if err != nil {
		t.Fatalf("el alta no tiene que fallar: %v", err)
	}
	if res.Publicado {
		t.Error("Publicado = true con un broker que no responde")
	}
	// Con margen, pero bien por debajo de los 3 s del gateway.
	if tardo > 2*catalogo.TimeoutPublicacionEnLinea {
		t.Errorf("tardó %v: el intento de publicar tiene que estar acotado", tardo)
	}
	if pendientes, _ := a.Pendientes(context.Background(), 10); len(pendientes) != 1 {
		t.Errorf("pendientes = %d, quiero 1: el evento tiene que quedar en el outbox", len(pendientes))
	}
}

// Si la escritura falla, no se publica nada: el evento no puede existir sin el
// cambio que lo generó.
func TestSiFallaLaEscrituraNoSePublica(t *testing.T) {
	svc, alm, pub := armar()
	alm.errGuardar = errors.New("mongo caído")

	if _, err := svc.AltaProveedor(context.Background(), catalogo.ProveedorNuevo{
		Codigo: "andes", Nombre: "Andes", CUIT: "30-andes",
	}); err == nil {
		t.Fatal("tenía que fallar")
	}
	if len(pub.sobres) != 0 {
		t.Error("se publicó un evento de un cambio que no se guardó")
	}
}

// El id de correlación de la request viaja en el sobre: es lo que permite
// seguir el ABM desde el gateway hasta el consumidor con un solo valor.
func TestElEventoLlevaElRequestIDDeLaRequest(t *testing.T) {
	svc, _, pub := armar()
	ctx := observabilidad.ConRequestID(context.Background(), "req-del-abm")

	if _, err := svc.AltaProveedor(ctx, catalogo.ProveedorNuevo{
		Codigo: "andes", Nombre: "Andes", CUIT: "30-andes",
	}); err != nil {
		t.Fatal(err)
	}
	if got := pub.sobres[0].RequestID; got != "req-del-abm" {
		t.Errorf("request_id del sobre = %q, quiero req-del-abm", got)
	}
}

// Las secuencias crecen de a uno por proveedor y no se mezclan entre
// proveedores: es lo que el consumidor usa para descartar un evento atrasado.
func TestLasSecuenciasSonPorProveedor(t *testing.T) {
	svc, _, pub := armar()
	alta(t, svc, "andes")
	alta(t, svc, "patagonia")
	if _, err := svc.GuardarProducto(context.Background(), "andes", productoDemo("PAN-1", 10)); err != nil {
		t.Fatal(err)
	}

	quiero := []int64{1, 1, 2}
	for i, s := range pub.sobres {
		if got := leerDatos(t, s).Secuencia; got != quiero[i] {
			t.Errorf("evento %d: secuencia = %d, quiero %d", i, got, quiero[i])
		}
	}
}

// jsonUnmarshal está acá para no repetir el import en cada helper.
func jsonUnmarshal(crudo []byte, destino any) error { return json.Unmarshal(crudo, destino) }

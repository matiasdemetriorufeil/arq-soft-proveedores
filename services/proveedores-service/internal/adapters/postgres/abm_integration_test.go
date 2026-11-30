//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/proveedores-service/internal/adapters/postgres"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/proveedores-service/internal/ports"
)

// proveedorABM es un id del rango que usa el ABM (catalogo.IDBaseABM y
// siguientes), así que no choca con los 11 del seed.
const proveedorABM = int64(1001)

const skuABM = "TEST-ABM-PANEL"

// cambioABM es el cambio que arma el ABM: trae el nombre y el CUIT del
// proveedor, para que el consumidor pueda darlo de alta.
func cambioABM(nombre, cuit string, productos []string, ofertas map[string]float64) ports.CambioListaPrecios {
	c := ports.CambioListaPrecios{
		EventoID:        fmt.Sprintf("evento-abm-%d", time.Now().UnixNano()),
		ProveedorID:     proveedorABM,
		ProveedorNombre: nombre,
		ProveedorCUIT:   cuit,
		Secuencia:       time.Now().UnixNano(),
	}
	for _, sku := range productos {
		c.Productos = append(c.Productos, ports.ProductoCambio{
			SKU: sku, Nombre: "Producto " + sku, Categoria: "paneles-prueba", Unidad: "unidad",
		})
	}
	for sku, precio := range ofertas {
		c.Ofertas = append(c.Ofertas, ports.OfertaCambio{
			ProductoSKU: sku, PrecioUnitario: precio, StockDisponible: 10,
		})
	}
	return c
}

func limpiarABM(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, sql := range []string{
		`DELETE FROM ofertas WHERE proveedor_id = ` + fmt.Sprint(proveedorABM),
		`DELETE FROM ofertas WHERE producto_sku LIKE 'TEST-ABM-%'`,
		`DELETE FROM skus_por_reindexar WHERE sku LIKE 'TEST-ABM-%'`,
		`DELETE FROM productos WHERE sku LIKE 'TEST-ABM-%'`,
		`DELETE FROM secuencias_proveedor WHERE proveedor_id = ` + fmt.Sprint(proveedorABM),
		`DELETE FROM proveedores WHERE id = ` + fmt.Sprint(proveedorABM),
	} {
		if _, err := poolCompartido.Exec(ctx, sql); err != nil {
			t.Fatalf("limpiar (%s): %v", sql, err)
		}
	}
}

func proveedorExiste(t *testing.T, id int64) (nombre, cuit string, existe bool) {
	t.Helper()
	err := poolCompartido.QueryRow(context.Background(),
		`SELECT nombre, cuit FROM proveedores WHERE id = $1`, id).Scan(&nombre, &cuit)
	if err != nil {
		return "", "", false
	}
	return nombre, cuit, true
}

func productoExiste(t *testing.T, sku string) bool {
	t.Helper()
	var n int
	if err := poolCompartido.QueryRow(context.Background(),
		`SELECT count(*) FROM productos WHERE sku = $1`, sku).Scan(&n); err != nil {
		t.Fatalf("contar productos: %v", err)
	}
	return n == 1
}

func pendienteDeIndexar(t *testing.T, sku string) bool {
	t.Helper()
	var n int
	if err := poolCompartido.QueryRow(context.Background(),
		`SELECT count(*) FROM skus_por_reindexar WHERE sku = $1`, sku).Scan(&n); err != nil {
		t.Fatalf("contar pendientes: %v", err)
	}
	return n == 1
}

// El alta del ABM crea la fila del proveedor: antes del ABM, los proveedores
// solo entraban por las migraciones. Tiene que escribirse antes de la secuencia,
// porque secuencias_proveedor la referencia.
func TestElAltaDelABMDaDeAltaAlProveedorYSuOferta(t *testing.T) {
	limpiarABM(t)
	t.Cleanup(func() { limpiarABM(t) })
	repo := postgres.NuevoRepo(poolCompartido)

	res := aplicar(t, repo, cambioABM("Proveedor de prueba ABM", "30-99999999-9",
		[]string{skuABM}, map[string]float64{skuABM: 95}))
	if !res.Aplicado {
		t.Fatalf("no se aplicó: %+v", res)
	}

	nombre, cuit, existe := proveedorExiste(t, proveedorABM)
	if !existe || nombre != "Proveedor de prueba ABM" || cuit != "30-99999999-9" {
		t.Fatalf("proveedor = %q / %q / existe=%v", nombre, cuit, existe)
	}
	if !productoExiste(t, skuABM) {
		t.Error("el producto tenía que quedar dado de alta")
	}
	// El SKU queda pendiente de indexar en la misma transacción: es lo que hace
	// durable la reindexación si Meilisearch está caído.
	if !pendienteDeIndexar(t, skuABM) {
		t.Error("el SKU tenía que quedar pendiente de indexar")
	}
	// Y se ve en el ranking.
	ofertas, err := repo.OfertasPorProducto(context.Background(), skuABM)
	if err != nil {
		t.Fatal(err)
	}
	if len(ofertas) != 1 || ofertas[0].PrecioUnitario != 95 {
		t.Errorf("ofertas = %+v", ofertas)
	}
}

// Una modificación del ABM que solo trae la identidad del proveedor actualiza
// su fila sin tocar el catálogo.
func TestLaModificacionDelProveedorNoBorraSusOfertas(t *testing.T) {
	limpiarABM(t)
	t.Cleanup(func() { limpiarABM(t) })
	repo := postgres.NuevoRepo(poolCompartido)
	aplicar(t, repo, cambioABM("Proveedor ABM", "30-99999999-9", []string{skuABM}, map[string]float64{skuABM: 95}))

	aplicar(t, repo, cambioABM("Proveedor ABM renombrado", "30-88888888-8", nil, nil))

	nombre, cuit, _ := proveedorExiste(t, proveedorABM)
	if nombre != "Proveedor ABM renombrado" || cuit != "30-88888888-8" {
		t.Errorf("proveedor = %q / %q", nombre, cuit)
	}
	ofertas, err := repo.OfertasPorProducto(context.Background(), skuABM)
	if err != nil {
		t.Fatal(err)
	}
	if len(ofertas) != 1 {
		t.Errorf("ofertas = %+v: la modificación del proveedor no toca el catálogo", ofertas)
	}
}

// La baja del ABM borra el producto cuando queda sin ninguna oferta: es lo que
// hace que desaparezca del ranking y del índice en vez de quedar sin precio.
func TestLaBajaBorraElProductoSiQuedaSinOfertas(t *testing.T) {
	limpiarABM(t)
	t.Cleanup(func() { limpiarABM(t) })
	repo := postgres.NuevoRepo(poolCompartido)
	aplicar(t, repo, cambioABM("Proveedor ABM", "30-99999999-9", []string{skuABM}, map[string]float64{skuABM: 95}))

	baja := cambioABM("Proveedor ABM", "30-99999999-9", nil, nil)
	baja.Bajas = []string{skuABM}
	baja.BorrarProductosSinOfertas = true
	res := aplicar(t, repo, baja)

	if !res.Aplicado {
		t.Fatalf("no se aplicó: %+v", res)
	}
	if productoExiste(t, skuABM) {
		t.Error("el producto tenía que quedar borrado: no le quedaba ninguna oferta")
	}
	// Sigue contando como tocado, para que el indexador borre su documento.
	if !pendienteDeIndexar(t, skuABM) {
		t.Error("el SKU borrado tiene que quedar pendiente: hay que sacarlo del índice")
	}
}

// Si otro proveedor sigue ofreciendo el SKU, el producto no se borra: solo se
// va la oferta de quien lo dio de baja. Por eso la decisión es del consumidor.
func TestLaBajaNoBorraElProductoQueOtroSigueOfreciendo(t *testing.T) {
	limpiarABM(t)
	t.Cleanup(func() {
		limpiarABM(t)
		limpiarFAV(t)
	})
	repo := postgres.NuevoRepo(poolCompartido)
	aplicar(t, repo, cambioABM("Proveedor ABM", "30-99999999-9", []string{skuABM}, map[string]float64{skuABM: 95}))
	// FAV ofrece el mismo SKU.
	aplicar(t, repo, cambio(false, []string{skuABM}, map[string]float64{skuABM: 120}, nil))

	baja := cambioABM("Proveedor ABM", "30-99999999-9", nil, nil)
	baja.Bajas = []string{skuABM}
	baja.BorrarProductosSinOfertas = true
	aplicar(t, repo, baja)

	if !productoExiste(t, skuABM) {
		t.Fatal("el producto no tenía que borrarse: otro proveedor lo sigue ofreciendo")
	}
	ofertas, err := repo.OfertasPorProducto(context.Background(), skuABM)
	if err != nil {
		t.Fatal(err)
	}
	if len(ofertas) != 1 || ofertas[0].ProveedorID != proveedorFAV {
		t.Errorf("ofertas = %+v: tenía que quedar solo la de FAV", ofertas)
	}
}

// La baja del proveedor retira su catálogo y después su fila. La secuencia se
// va con él porque la referencia; lo que sigue protegiendo contra reprocesar es
// eventos_procesados, que es por evento_id (ADR-015).
func TestLaBajaDelProveedorBorraSuFilaYSuSecuencia(t *testing.T) {
	limpiarABM(t)
	t.Cleanup(func() { limpiarABM(t) })
	repo := postgres.NuevoRepo(poolCompartido)
	aplicar(t, repo, cambioABM("Proveedor ABM", "30-99999999-9", []string{skuABM}, map[string]float64{skuABM: 95}))

	baja := cambioABM("Proveedor ABM", "30-99999999-9", nil, nil)
	baja.Completa = true
	baja.ProveedorBaja = true
	baja.BorrarProductosSinOfertas = true
	if res := aplicar(t, repo, baja); !res.Aplicado {
		t.Fatalf("no se aplicó: %+v", res)
	}

	if _, _, existe := proveedorExiste(t, proveedorABM); existe {
		t.Error("el proveedor tenía que quedar borrado")
	}
	var secuencias int
	if err := poolCompartido.QueryRow(context.Background(),
		`SELECT count(*) FROM secuencias_proveedor WHERE proveedor_id = $1`, proveedorABM).Scan(&secuencias); err != nil {
		t.Fatal(err)
	}
	if secuencias != 0 {
		t.Error("la secuencia tenía que irse con el proveedor")
	}
	if productoExiste(t, skuABM) {
		t.Error("el producto quedó sin ofertas: tenía que borrarse")
	}
}

// Dos proveedores no pueden tener el mismo nombre (es UNIQUE). El error llega
// envuelto en ports.ErrCambioRechazado, y por eso el consumidor lo manda
// directo a la DLQ en lugar de gastar tres entregas.
func TestUnNombreRepetidoDevuelveCambioRechazado(t *testing.T) {
	limpiarABM(t)
	t.Cleanup(func() { limpiarABM(t) })
	repo := postgres.NuevoRepo(poolCompartido)

	// "FAV (tienda de ropa)" es el nombre del proveedor 11, del seed.
	_, err := repo.AplicarListaPrecios(context.Background(),
		cambioABM("FAV (tienda de ropa)", "30-99999999-9", nil, nil))
	if !errors.Is(err, ports.ErrCambioRechazado) {
		t.Fatalf("err = %v, quiero ErrCambioRechazado", err)
	}
	if _, _, existe := proveedorExiste(t, proveedorABM); existe {
		t.Error("la transacción tenía que deshacerse entera")
	}
}

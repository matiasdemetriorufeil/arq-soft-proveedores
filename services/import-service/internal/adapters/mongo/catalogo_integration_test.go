//go:build integration

package mongo_test

import (
	"context"
	"testing"
	"time"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/mensajeria"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/import-service/internal/adapters/mongo"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/import-service/internal/catalogo"
)

// catalogoNuevo usa una base por test, igual que almacenNuevo.
func catalogoNuevo(t *testing.T) *mongo.AlmacenCatalogo {
	t.Helper()
	a := mongo.NuevoCatalogo(cliente, "test_"+mensajeria.NuevoID()[:8])
	if err := a.CrearIndicesCatalogo(context.Background()); err != nil {
		t.Fatal(err)
	}
	return a
}

func cambioDe(codigo string, id, secuencia int64, publicado bool, productos ...catalogo.Producto) catalogo.Cambio {
	sobre, _ := mensajeria.NuevoSobre(context.Background(), mensajeria.TipoListaPreciosActualizada, 1,
		time.Now(), "req-integracion", mensajeria.ListaPreciosActualizada{Secuencia: secuencia})
	return catalogo.Cambio{
		ID:        mensajeria.NuevoID(),
		Operacion: catalogo.OpAltaProveedor,
		CreadoEn:  time.Now().UTC(),
		Proveedor: catalogo.Proveedor{
			ID: id, Codigo: codigo, Nombre: "Proveedor " + codigo, CUIT: "30-" + codigo,
			Secuencia: secuencia, Productos: productos, ActualizadoEn: time.Now().UTC(),
		},
		Evento: &catalogo.EventoOutbox{Sobre: sobre, Publicado: publicado},
	}
}

// El estado de un proveedor es su cambio de mayor secuencia: eso es lo que
// permite guardar un documento por operación y seguir teniendo "lo vigente".
func TestUltimoCambioDevuelveElDeMayorSecuencia(t *testing.T) {
	a := catalogoNuevo(t)
	ctx := context.Background()

	for _, c := range []catalogo.Cambio{
		cambioDe("andes", 1000, 1, true, catalogo.Producto{SKU: "PAN-1", Nombre: "Panel", Categoria: "paneles", PrecioUnitario: 100}),
		cambioDe("andes", 1000, 2, true, catalogo.Producto{SKU: "PAN-1", Nombre: "Panel", Categoria: "paneles", PrecioUnitario: 80}),
	} {
		if err := a.Guardar(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	got, ok, err := a.UltimoCambio(ctx, "andes")
	if err != nil || !ok {
		t.Fatalf("UltimoCambio: ok=%v err=%v", ok, err)
	}
	if got.Proveedor.Secuencia != 2 {
		t.Errorf("secuencia = %d, quiero 2", got.Proveedor.Secuencia)
	}
	if len(got.Proveedor.Productos) != 1 || got.Proveedor.Productos[0].PrecioUnitario != 80 {
		t.Errorf("catálogo = %+v", got.Proveedor.Productos)
	}
	// El sobre vuelve entero: es lo que se publica después.
	if got.Evento == nil || got.Evento.Sobre.RequestID != "req-integracion" {
		t.Errorf("evento = %+v", got.Evento)
	}

	if _, ok, err := a.UltimoCambio(ctx, "no-existe"); ok || err != nil {
		t.Errorf("un proveedor que nunca se tocó: ok=%v err=%v", ok, err)
	}
}

// Dos cambios con la misma secuencia del mismo proveedor no pueden convivir: el
// índice único es lo que evita que dos escrituras en paralelo generen dos
// eventos con la misma secuencia, que el consumidor descartaría.
func TestDosCambiosConLaMismaSecuenciaNoEntran(t *testing.T) {
	a := catalogoNuevo(t)
	ctx := context.Background()

	if err := a.Guardar(ctx, cambioDe("andes", 1000, 1, true)); err != nil {
		t.Fatal(err)
	}
	if err := a.Guardar(ctx, cambioDe("andes", 1000, 1, true)); err == nil {
		t.Fatal("la segunda escritura con la misma secuencia tenía que fallar")
	}
	// Otro proveedor sí puede tener su propia secuencia 1.
	if err := a.Guardar(ctx, cambioDe("patagonia", 1001, 1, true)); err != nil {
		t.Fatalf("las secuencias son por proveedor: %v", err)
	}
}

func TestEstadosDevuelveLoVigenteDeCadaProveedor(t *testing.T) {
	a := catalogoNuevo(t)
	ctx := context.Background()
	for _, c := range []catalogo.Cambio{
		cambioDe("andes", 1000, 1, true),
		cambioDe("andes", 1000, 2, true, catalogo.Producto{SKU: "PAN-1", Nombre: "Panel", Categoria: "paneles"}),
		cambioDe("patagonia", 1001, 1, true),
	} {
		if err := a.Guardar(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	estados, err := a.Estados(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(estados) != 2 {
		t.Fatalf("estados = %+v, quiero 2 proveedores", estados)
	}
	// Vienen ordenados por código.
	if estados[0].Codigo != "andes" || estados[0].Secuencia != 2 || len(estados[0].Productos) != 1 {
		t.Errorf("andes = %+v", estados[0])
	}
	if estados[1].Codigo != "patagonia" {
		t.Errorf("patagonia = %+v", estados[1])
	}
}

// Los ids del ABM arrancan arriba de los del seed de proveedores-service, que
// van del 1 al 11.
func TestProximoProveedorIDArrancaEnLaBaseDelABM(t *testing.T) {
	a := catalogoNuevo(t)
	ctx := context.Background()

	id, err := a.ProximoProveedorID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if id != catalogo.IDBaseABM {
		t.Fatalf("id = %d, quiero %d", id, catalogo.IDBaseABM)
	}

	if err := a.Guardar(ctx, cambioDe("andes", catalogo.IDBaseABM, 1, true)); err != nil {
		t.Fatal(err)
	}
	if id, err = a.ProximoProveedorID(ctx); err != nil || id != catalogo.IDBaseABM+1 {
		t.Fatalf("id = %d (err %v), quiero %d", id, err, catalogo.IDBaseABM+1)
	}

	// Un proveedor declarado con un id del seed no baja la numeración del ABM.
	if err := a.Guardar(ctx, cambioDe("del-seed", 1, 1, true)); err != nil {
		t.Fatal(err)
	}
	if id, err = a.ProximoProveedorID(ctx); err != nil || id != catalogo.IDBaseABM+1 {
		t.Fatalf("id = %d (err %v), quiero %d", id, err, catalogo.IDBaseABM+1)
	}
}

// El outbox: los pendientes salen por secuencia ascendente, que es el orden en
// que hay que publicarlos, y marcarlos publicados los saca de la cola.
func TestPendientesYMarcarPublicado(t *testing.T) {
	a := catalogoNuevo(t)
	ctx := context.Background()
	segundo := cambioDe("andes", 1000, 2, false)
	for _, c := range []catalogo.Cambio{
		cambioDe("andes", 1000, 3, false),
		segundo,
		cambioDe("andes", 1000, 1, true), // ya publicado: no es pendiente
	} {
		if err := a.Guardar(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	pendientes, err := a.Pendientes(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pendientes) != 2 {
		t.Fatalf("pendientes = %d, quiero 2", len(pendientes))
	}
	if pendientes[0].Proveedor.Secuencia != 2 || pendientes[1].Proveedor.Secuencia != 3 {
		t.Errorf("orden = %d, %d; quiero 2 y después 3",
			pendientes[0].Proveedor.Secuencia, pendientes[1].Proveedor.Secuencia)
	}

	if err := a.MarcarPublicado(ctx, segundo.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if pendientes, err = a.Pendientes(ctx, 10); err != nil || len(pendientes) != 1 {
		t.Fatalf("pendientes = %d (err %v), quiero 1", len(pendientes), err)
	}
	if err := a.MarcarPublicado(ctx, "no-existe", time.Now()); err == nil {
		t.Error("marcar un cambio que no está tenía que fallar")
	}
}

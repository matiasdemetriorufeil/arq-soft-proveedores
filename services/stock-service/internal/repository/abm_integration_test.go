//go:build integration

package repository_test

import (
	"context"
	"errors"
	"testing"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/stock-service/internal/repository"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/stock-service/internal/service"
)

// SKUs propios de los tests del ABM, por lo mismo que el resto del paquete: la
// base es compartida entre tests.
const (
	skuABMAlta         = "TEST-ABM-ALTA"
	skuABMModificacion = "TEST-ABM-MOD"
	skuABMBaja         = "TEST-ABM-BAJA"
	skuABMReferenciado = "TEST-ABM-REFERENCIADO"
)

func borrarSKU(t *testing.T, sku string) {
	t.Helper()
	ctx := context.Background()
	if _, err := poolCompartido.Exec(ctx, `DELETE FROM reservas WHERE sku = $1`, sku); err != nil {
		t.Fatalf("limpiar reservas de %s: %v", sku, err)
	}
	if _, err := poolCompartido.Exec(ctx, `DELETE FROM stock_productos WHERE sku = $1`, sku); err != nil {
		t.Fatalf("limpiar stock de %s: %v", sku, err)
	}
}

func disponibleDe(t *testing.T, sku string) (disponible, reservado int, existe bool) {
	t.Helper()
	err := poolCompartido.QueryRow(context.Background(),
		`SELECT disponible, reservado FROM stock_productos WHERE sku = $1`, sku).
		Scan(&disponible, &reservado)
	if err != nil {
		return 0, 0, false
	}
	return disponible, reservado, true
}

// El alta llega a la base y el segundo intento del mismo SKU da la violación de
// clave única traducida a ErrSKUDuplicado: es la carrera entre dos altas.
func TestInsertarStockYAltaRepetida(t *testing.T) {
	borrarSKU(t, skuABMAlta)
	t.Cleanup(func() { borrarSKU(t, skuABMAlta) })
	repo := repository.NuevoRepo(poolCompartido)
	ctx := context.Background()

	st, err := repo.InsertarStock(ctx, skuABMAlta, 7, 2)
	if err != nil {
		t.Fatalf("InsertarStock: %v", err)
	}
	if st.SKU != skuABMAlta || st.Disponible != 7 || st.Reservado != 0 || st.Minimo != 2 {
		t.Errorf("stock = %+v", st)
	}

	if _, err := repo.InsertarStock(ctx, skuABMAlta, 99, 0); !errors.Is(err, repository.ErrSKUDuplicado) {
		t.Fatalf("segunda alta: err = %v, quiero ErrSKUDuplicado", err)
	}
	if disponible, _, _ := disponibleDe(t, skuABMAlta); disponible != 7 {
		t.Errorf("disponible = %d: el alta rechazada pisó la fila que ya estaba", disponible)
	}
}

// La modificación del ABM no toca `reservado`: esas unidades están
// comprometidas con una reserva y solo las mueve la reserva.
func TestModificarStockNoTocaElReservado(t *testing.T) {
	prepararSKU(t, skuABMModificacion, 10, 1)
	t.Cleanup(func() { borrarSKU(t, skuABMModificacion) })
	repo := repository.NuevoRepo(poolCompartido)
	svc := service.NuevoServicio(repo)
	ctx := context.Background()

	if _, _, err := svc.Reservar(ctx, skuABMModificacion, 4, "clave-abm-mod"); err != nil {
		t.Fatalf("Reservar: %v", err)
	}
	st, err := svc.ModificarStock(ctx, skuABMModificacion, 50, 5)
	if err != nil {
		t.Fatalf("ModificarStock: %v", err)
	}
	if st.Disponible != 50 || st.Minimo != 5 {
		t.Errorf("stock = %+v", st)
	}
	if st.Reservado != 4 {
		t.Errorf("reservado = %d, quiero que siga en 4", st.Reservado)
	}
}

// La baja de un SKU sin referencias lo borra; releer da el error de negocio.
func TestEliminarStockSinReferenciasLoBorra(t *testing.T) {
	prepararSKU(t, skuABMBaja, 3, 0)
	t.Cleanup(func() { borrarSKU(t, skuABMBaja) })
	svc := service.NuevoServicio(repository.NuevoRepo(poolCompartido))
	ctx := context.Background()

	if err := svc.EliminarStock(ctx, skuABMBaja); err != nil {
		t.Fatalf("EliminarStock: %v", err)
	}
	if _, _, existe := disponibleDe(t, skuABMBaja); existe {
		t.Error("la fila tenía que quedar borrada")
	}
	if _, err := svc.Stock(ctx, skuABMBaja); !errors.Is(err, service.ErrProductoNoEncontrado) {
		t.Errorf("después de la baja, Stock = %v, quiero ErrProductoNoEncontrado", err)
	}
}

// Con una reserva histórica, la foreign key impide el borrado. Se prueba con
// una reserva CANCELADA —sin unidades reservadas— para que el rechazo venga de
// la base y no del chequeo de `reservado > 0` de la capa de negocio: son dos
// redes distintas y las dos tienen que estar.
func TestEliminarStockConReservaHistoricaLoRechazaLaBase(t *testing.T) {
	prepararSKU(t, skuABMReferenciado, 5, 0)
	t.Cleanup(func() { borrarSKU(t, skuABMReferenciado) })
	ctx := context.Background()

	if _, err := poolCompartido.Exec(ctx, `
		INSERT INTO reservas (id, sku, cantidad, clave_idempotencia, estado)
		VALUES (gen_random_uuid(), $1, 1, $2, 'CANCELADA')`,
		skuABMReferenciado, "clave-abm-ref"); err != nil {
		t.Fatalf("preparar la reserva histórica: %v", err)
	}

	svc := service.NuevoServicio(repository.NuevoRepo(poolCompartido))
	if err := svc.EliminarStock(ctx, skuABMReferenciado); !errors.Is(err, service.ErrStockEnUso) {
		t.Fatalf("err = %v, quiero ErrStockEnUso", err)
	}
	if _, _, existe := disponibleDe(t, skuABMReferenciado); !existe {
		t.Error("la baja rechazada no puede haber borrado la fila")
	}
}

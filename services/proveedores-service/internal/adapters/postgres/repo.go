// Package postgres implementa los puertos de persistencia sobre PostgreSQL con pgx.
package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/proveedores-service/internal/domain"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/proveedores-service/internal/ports"
)

// TimeoutConsulta es el tiempo máximo de cada consulta a la base.
const TimeoutConsulta = 2 * time.Second

// Repo implementa ports.OfertasRepo y ports.Salud.
type Repo struct {
	pool *pgxpool.Pool
}

var (
	_ ports.OfertasRepo  = (*Repo)(nil)
	_ ports.CatalogoRepo = (*Repo)(nil)
	_ ports.Salud        = (*Repo)(nil)
)

// queryCatalogo trae el catálogo entero en una consulta, ordenado por proveedor
// y por SKU, para poder agruparlo recorriendo las filas una sola vez. El LEFT
// JOIN incluye a los proveedores que no tienen ninguna oferta: también hay que
// poder administrarlos.
const queryCatalogo = `
SELECT pr.id, pr.nombre, pr.cuit,
       o.producto_sku, p.nombre, p.categoria, p.unidad,
       o.precio_unitario, o.descuento_pct, o.cantidad_minima_descuento,
       o.flete, o.stock_disponible
  FROM proveedores pr
  LEFT JOIN ofertas o ON o.proveedor_id = pr.id
  LEFT JOIN productos p ON p.sku = o.producto_sku
 ORDER BY pr.nombre, o.producto_sku`

// ProveedoresDelCatalogo devuelve todos los proveedores con sus ofertas.
func (r *Repo) ProveedoresDelCatalogo(ctx context.Context) ([]ports.ProveedorDelCatalogo, error) {
	ctx, cancel := context.WithTimeout(ctx, TimeoutConsulta)
	defer cancel()

	rows, err := r.pool.Query(ctx, queryCatalogo)
	if err != nil {
		return nil, fmt.Errorf("consultar el catálogo: %w", err)
	}
	defer rows.Close()

	proveedores := make([]ports.ProveedorDelCatalogo, 0, 16)
	for rows.Next() {
		var (
			id                          int64
			nombre, cuit                string
			sku, pNombre, pCat, pUnidad *string
			precio, desc, flete         *float64
			minDesc, stock              *int32
		)
		if err := rows.Scan(&id, &nombre, &cuit, &sku, &pNombre, &pCat, &pUnidad,
			&precio, &desc, &minDesc, &flete, &stock); err != nil {
			return nil, fmt.Errorf("leer el catálogo: %w", err)
		}
		// Las filas vienen ordenadas por proveedor, así que basta mirar la última.
		if len(proveedores) == 0 || proveedores[len(proveedores)-1].ID != id {
			proveedores = append(proveedores, ports.ProveedorDelCatalogo{
				ID: id, Nombre: nombre, CUIT: cuit,
				Ofertas: make([]ports.OfertaDelCatalogo, 0, 4),
			})
		}
		if sku == nil {
			continue // proveedor sin ofertas
		}
		p := &proveedores[len(proveedores)-1]
		p.Ofertas = append(p.Ofertas, ports.OfertaDelCatalogo{
			SKU:                     *sku,
			Nombre:                  valor(pNombre),
			Categoria:               valor(pCat),
			Unidad:                  valor(pUnidad),
			PrecioUnitario:          *precio,
			DescuentoPct:            *desc,
			CantidadMinimaDescuento: int(*minDesc),
			Flete:                   *flete,
			StockDisponible:         int(*stock),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recorrer el catálogo: %w", err)
	}
	return proveedores, nil
}

// valor desreferencia un texto que puede venir nulo del LEFT JOIN.
func valor(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// NuevoRepo crea el repositorio sobre un pool ya abierto.
func NuevoRepo(pool *pgxpool.Pool) *Repo {
	return &Repo{pool: pool}
}

// NuevoPool abre un pool pgx a partir de DATABASE_URL.
func NuevoPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL inválida: %w", err)
	}
	cfg.ConnConfig.ConnectTimeout = TimeoutConsulta
	// Instrumenta el acceso a la base: cada consulta —y cada intento de conexión
	// que haga el pool— abre su span dentro de la traza de la request (ver
	// tracer.go).
	cfg.ConnConfig.Tracer = NuevoTracer(nil)
	return pgxpool.NewWithConfig(ctx, cfg)
}

// El LEFT JOIN desde productos permite distinguir en una sola consulta
// "el SKU no existe" (0 filas) de "existe pero no tiene ofertas" (1 fila con
// columnas de oferta en NULL).
const queryOfertas = `
SELECT o.proveedor_id,
       pr.nombre,
       o.precio_unitario::float8,
       o.descuento_pct::float8,
       o.cantidad_minima_descuento,
       o.flete::float8,
       o.stock_disponible
FROM productos p
LEFT JOIN ofertas o      ON o.producto_sku = p.sku
LEFT JOIN proveedores pr ON pr.id = o.proveedor_id
WHERE p.sku = $1`

// OfertasPorProducto devuelve las ofertas del SKU o domain.ErrProductoNoEncontrado.
func (r *Repo) OfertasPorProducto(ctx context.Context, sku string) ([]domain.Oferta, error) {
	ctx, cancel := context.WithTimeout(ctx, TimeoutConsulta)
	defer cancel()

	rows, err := r.pool.Query(ctx, queryOfertas, sku)
	if err != nil {
		return nil, fmt.Errorf("consultar ofertas: %w", err)
	}
	defer rows.Close()

	existe := false
	ofertas := make([]domain.Oferta, 0)
	for rows.Next() {
		existe = true
		var (
			provID              *int64
			provNombre          *string
			precio, desc, flete *float64
			minDesc, stock      *int32
		)
		if err := rows.Scan(&provID, &provNombre, &precio, &desc, &minDesc, &flete, &stock); err != nil {
			return nil, fmt.Errorf("leer oferta: %w", err)
		}
		if provID == nil {
			continue // producto sin ofertas
		}
		ofertas = append(ofertas, domain.Oferta{
			ProveedorID:             *provID,
			ProveedorNombre:         *provNombre,
			ProductoSKU:             sku,
			PrecioUnitario:          *precio,
			DescuentoPct:            *desc,
			CantidadMinimaDescuento: int(*minDesc),
			Flete:                   *flete,
			StockDisponible:         int(*stock),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recorrer ofertas: %w", err)
	}
	if !existe {
		return nil, domain.ErrProductoNoEncontrado
	}
	return ofertas, nil
}

// Ping verifica que la base responda dentro del timeout.
func (r *Repo) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, TimeoutConsulta)
	defer cancel()
	return r.pool.Ping(ctx)
}

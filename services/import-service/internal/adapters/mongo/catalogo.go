package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/matiasdemetriorufeil/arq-soft-proveedores/pkg/mensajeria"
	"github.com/matiasdemetriorufeil/arq-soft-proveedores/services/import-service/internal/catalogo"
)

// coleccionCatalogo guarda un documento por operación del ABM, con el estado
// del proveedor que quedó después y el evento a publicar (outbox) en el mismo
// documento. Es una colección aparte de `importaciones` porque son dos cosas
// distintas: ahí cada documento es un intento de sincronización con FAV, acá
// una operación que hizo una persona (ADR-015).
const coleccionCatalogo = "catalogo_cambios"

// AlmacenCatalogo implementa catalogo.Almacen sobre MongoDB.
type AlmacenCatalogo struct {
	col *mongo.Collection
}

var _ catalogo.Almacen = (*AlmacenCatalogo)(nil)

// NuevoCatalogo arma el almacén del ABM sobre la base dada.
func NuevoCatalogo(cliente *mongo.Client, base string) *AlmacenCatalogo {
	return &AlmacenCatalogo{col: cliente.Database(base).Collection(coleccionCatalogo)}
}

// CrearIndicesCatalogo es idempotente, igual que CrearIndices.
func (a *AlmacenCatalogo) CrearIndicesCatalogo(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*TimeoutOperacion)
	defer cancel()
	_, err := a.col.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			// El último cambio de un proveedor, y que no haya dos con la misma
			// secuencia: es lo que ordena los eventos de ese proveedor.
			Keys:    bson.D{{Key: "proveedor.codigo", Value: 1}, {Key: "proveedor.secuencia", Value: -1}},
			Options: options.Index().SetName("catalogo_secuencia_unica").SetUnique(true),
		},
		{
			Keys: bson.D{{Key: "evento.publicado", Value: 1}, {Key: "proveedor.secuencia", Value: 1}},
			Options: options.Index().SetName("catalogo_outbox_pendientes").
				SetPartialFilterExpression(bson.D{{Key: "evento.publicado", Value: false}}),
		},
		{
			// Para buscar el id más alto al dar de alta un proveedor nuevo.
			Keys:    bson.D{{Key: "proveedor.id", Value: -1}},
			Options: options.Index().SetName("catalogo_por_proveedor_id"),
		},
	})
	return err
}

type docProveedor struct {
	ID            int64               `bson:"id"`
	Codigo        string              `bson:"codigo"`
	Nombre        string              `bson:"nombre"`
	CUIT          string              `bson:"cuit"`
	Secuencia     int64               `bson:"secuencia"`
	Productos     []catalogo.Producto `bson:"productos"`
	Baja          bool                `bson:"baja"`
	ActualizadoEn time.Time           `bson:"actualizado_en"`
}

type docCambio struct {
	ID        string       `bson:"_id"`
	Operacion string       `bson:"operacion"`
	Proveedor docProveedor `bson:"proveedor"`
	CreadoEn  time.Time    `bson:"creado_en"`
	Evento    *docEvento   `bson:"evento,omitempty"`
}

func aDocCambio(c catalogo.Cambio) (docCambio, error) {
	productos := c.Proveedor.Productos
	if productos == nil {
		productos = []catalogo.Producto{}
	}
	d := docCambio{
		ID:        c.ID,
		Operacion: c.Operacion,
		CreadoEn:  c.CreadoEn,
		Proveedor: docProveedor{
			ID: c.Proveedor.ID, Codigo: c.Proveedor.Codigo, Nombre: c.Proveedor.Nombre,
			CUIT: c.Proveedor.CUIT, Secuencia: c.Proveedor.Secuencia, Productos: productos,
			Baja: c.Proveedor.Baja, ActualizadoEn: c.Proveedor.ActualizadoEn,
		},
	}
	if c.Evento != nil {
		sobre, err := json.Marshal(c.Evento.Sobre)
		if err != nil {
			return docCambio{}, err
		}
		d.Evento = &docEvento{
			EventoID: c.Evento.Sobre.EventoID, Tipo: c.Evento.Sobre.Tipo,
			Sobre: string(sobre), Publicado: c.Evento.Publicado,
		}
		if c.Evento.Publicado {
			t := c.Evento.PublicadoEn
			d.Evento.PublicadoEn = &t
		}
	}
	return d, nil
}

func deDocProveedor(d docProveedor) catalogo.Proveedor {
	productos := d.Productos
	if productos == nil {
		productos = []catalogo.Producto{}
	}
	return catalogo.Proveedor{
		ID: d.ID, Codigo: d.Codigo, Nombre: d.Nombre, CUIT: d.CUIT,
		Secuencia: d.Secuencia, Productos: productos, Baja: d.Baja,
		ActualizadoEn: d.ActualizadoEn,
	}
}

func deDocCambio(d docCambio) (catalogo.Cambio, error) {
	c := catalogo.Cambio{
		ID: d.ID, Operacion: d.Operacion, CreadoEn: d.CreadoEn,
		Proveedor: deDocProveedor(d.Proveedor),
	}
	if d.Evento != nil {
		var s mensajeria.Sobre
		if err := json.Unmarshal([]byte(d.Evento.Sobre), &s); err != nil {
			return catalogo.Cambio{}, fmt.Errorf("evento %s ilegible: %w", d.Evento.EventoID, err)
		}
		c.Evento = &catalogo.EventoOutbox{Sobre: s, Publicado: d.Evento.Publicado}
		if d.Evento.PublicadoEn != nil {
			c.Evento.PublicadoEn = *d.Evento.PublicadoEn
		}
	}
	return c, nil
}

// UltimoCambio devuelve el cambio de mayor secuencia de ese proveedor.
func (a *AlmacenCatalogo) UltimoCambio(ctx context.Context, codigo string) (catalogo.Cambio, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, TimeoutOperacion)
	defer cancel()
	var d docCambio
	err := a.col.FindOne(ctx,
		bson.D{{Key: "proveedor.codigo", Value: codigo}},
		options.FindOne().SetSort(bson.D{{Key: "proveedor.secuencia", Value: -1}})).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return catalogo.Cambio{}, false, nil
	}
	if err != nil {
		return catalogo.Cambio{}, false, err
	}
	c, err := deDocCambio(d)
	return c, err == nil, err
}

// Estados devuelve el estado actual de cada proveedor: el documento de mayor
// secuencia de cada código. Se agrupa en la base y no en memoria para no traer
// el historial completo del ABM.
func (a *AlmacenCatalogo) Estados(ctx context.Context) ([]catalogo.Proveedor, error) {
	ctx, cancel := context.WithTimeout(ctx, TimeoutOperacion)
	defer cancel()
	cur, err := a.col.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$sort", Value: bson.D{{Key: "proveedor.secuencia", Value: -1}}}},
		{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: "$proveedor.codigo"},
			{Key: "proveedor", Value: bson.D{{Key: "$first", Value: "$proveedor"}}},
		}}},
		{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
	})
	if err != nil {
		return nil, err
	}
	var filas []struct {
		Proveedor docProveedor `bson:"proveedor"`
	}
	if err := cur.All(ctx, &filas); err != nil {
		return nil, err
	}
	out := make([]catalogo.Proveedor, 0, len(filas))
	for _, f := range filas {
		out = append(out, deDocProveedor(f.Proveedor))
	}
	return out, nil
}

// ProximoProveedorID devuelve el id más alto que haya usado el ABM más uno, y
// nunca menos que catalogo.IDBaseABM: así no choca con los del seed de
// proveedores-service.
func (a *AlmacenCatalogo) ProximoProveedorID(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, TimeoutOperacion)
	defer cancel()
	var d docCambio
	err := a.col.FindOne(ctx, bson.D{},
		options.FindOne().SetSort(bson.D{{Key: "proveedor.id", Value: -1}})).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return catalogo.IDBaseABM, nil
	}
	if err != nil {
		return 0, err
	}
	if d.Proveedor.ID < catalogo.IDBaseABM {
		return catalogo.IDBaseABM, nil
	}
	return d.Proveedor.ID + 1, nil
}

// Guardar inserta el cambio. Es una sola escritura: el evento del outbox entra
// junto con el cambio o no entra ninguno de los dos.
func (a *AlmacenCatalogo) Guardar(ctx context.Context, c catalogo.Cambio) error {
	d, err := aDocCambio(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, TimeoutOperacion)
	defer cancel()
	_, err = a.col.InsertOne(ctx, d)
	return err
}

// Pendientes devuelve los cambios con el evento sin publicar, por secuencia
// ascendente: el orden en que hay que publicarlos.
func (a *AlmacenCatalogo) Pendientes(ctx context.Context, limite int) ([]catalogo.Cambio, error) {
	ctx, cancel := context.WithTimeout(ctx, TimeoutOperacion)
	defer cancel()
	cur, err := a.col.Find(ctx,
		bson.D{{Key: "evento.publicado", Value: false}},
		options.Find().SetSort(bson.D{{Key: "proveedor.secuencia", Value: 1}}).SetLimit(int64(limite)))
	if err != nil {
		return nil, err
	}
	var docs []docCambio
	if err := cur.All(ctx, &docs); err != nil {
		return nil, err
	}
	out := make([]catalogo.Cambio, 0, len(docs))
	for _, d := range docs {
		c, err := deDocCambio(d)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// MarcarPublicado registra que el broker confirmó el evento.
func (a *AlmacenCatalogo) MarcarPublicado(ctx context.Context, id string, en time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, TimeoutOperacion)
	defer cancel()
	res, err := a.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "evento.publicado", Value: true},
			{Key: "evento.publicado_en", Value: en},
		}}})
	if err != nil {
		return err
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("cambio de catálogo %s no encontrado", id)
	}
	return nil
}

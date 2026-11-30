# ADR-016 — El ABM de stock es sincrónico y no publica eventos

- **Estado:** aceptado e implementado
- **Fecha:** 2026-11-30
- **Entrega:** final (04/12)
- **Decisión de la consigna:** D2 (comunicación entre servicios) y D4 (consistencia y concurrencia), aplicadas a la escritura del stock: por qué esta escritura no usa el broker y cómo convive con la reserva sin sobreventa.

## Contexto

`stock-service` solo sabía **consultar** (`GET /api/v1/stock/{sku}`) y **reservar**
(`POST /api/v1/stock/reservas`). Las filas de `stock_productos` entraban
únicamente por el seed de las migraciones, así que incorporar un producto al
stock pedía reconstruir la base. El profesor marcó la falta de un ABM de stock
por API.

Lo que condiciona la decisión:

- `stock-service` es el de **arquitectura en capas** ([ADR-002](ADR-002-arquitectura-interna.md)):
  `handler → service → repository`, y `repository` es el único que escribe SQL.
- La reserva protege contra sobreventa con `SELECT … FOR UPDATE` sobre la fila
  del SKU ([ADR-004](ADR-004-consistencia-y-concurrencia.md), RN-13). Un ABM que
  escriba la misma fila tiene que entrar en ese esquema.
- `reservado` no es un dato libre: son unidades comprometidas con una reserva ya
  confirmada.
- `reservas` y `ordenes_reposicion` tienen una foreign key contra
  `stock_productos(sku)`.

## Opciones evaluadas

1. **ABM sincrónico, sin evento.** El handler escribe y responde. La respuesta
   ya refleja el estado final.
2. **ABM que publica un evento,** por simetría con el ABM de catálogo
   ([ADR-015](ADR-015-abm-catalogo.md)).
3. **ABM que además avisa a `proveedores-service`** para que el stock se vea en
   el ranking.

## Qué elegimos

La opción 1, en las tres capas:

| Método y ruta | Operación |
|---|---|
| `POST /api/v1/stock/productos` | alta: `sku`, `disponible`, `minimo` |
| `PUT /api/v1/stock/productos/{sku}` | fija `disponible` y `minimo` |
| `DELETE /api/v1/stock/productos/{sku}` | baja |

- El SQL y la traducción de SQLSTATE (`23505` → `ErrSKUDuplicado`, `23503` →
  `ErrFilaReferenciada`) van en `repository`; las reglas en `service`; la
  traducción a `problem+json` en `handler`, con dos códigos nuevos:
  `SKU_YA_EXISTE` y `STOCK_EN_USO`, los dos `409`.
- **`reservado` no es editable.** El alta lo crea en 0 y la modificación no lo
  toca: solo lo mueven las reservas.
- **La modificación va dentro de una transacción que primero bloquea la fila**
  con `FOR UPDATE`. Escribe un `disponible` absoluto, así que contra una reserva
  simultánea el lock ordena las dos operaciones en lugar de que las dos lean el
  mismo valor y una pise a la otra.
- **La baja se rechaza** con unidades reservadas (mensaje que dice cuántas) y
  también si la foreign key encuentra reservas u órdenes que referencian el SKU.
  Se chequean las dos cosas: la primera explica qué pasa, la segunda es la red de
  la base.
- **`PUT` pide los dos campos editables.** Una modificación parcial dejaría el
  mínimo en un valor que el cliente no eligió.
- Las rutas cuelgan de `/api/v1/stock/productos` y no de `/api/v1/stock`, porque
  el gateway reenvía el prefijo `/api/v1/stock/` completo: un `POST` sin la barra
  quedaría afuera. **El gateway no se tocó.**

## Por qué

El stock es un dato **privado de `stock-service`** ([ADR-003](ADR-003-persistencia.md)):
nadie más lo cachea, lo indexa ni lo deriva. El `stock_disponible` que aparece en
el ranking y en la búsqueda es **otro dato**: es el del proveedor, que viene en
las ofertas, y no tiene nada que ver con nuestro stock interno. Así que no hay
ninguna vista que invalidar y un evento no tendría consumidor: sería el mismo caso
por el que se retiró `StockBajoMinimo` ([ADR-005](ADR-005-comunicacion.md)).

La asimetría con el ABM de catálogo es justamente el punto: ahí el evento existe
porque hay **tres vistas derivadas** en **otro servicio** (el ranking en
PostgreSQL, la caché en Redis, el índice en Meilisearch) y porque quien escribe y
quien aplica son servicios distintos. Acá no hay ninguna de las dos cosas. Usar
la cola igual sería ceremonia: un `202` en lugar de un `201`, un estado que el
cliente no puede leer de inmediato y una cola más que operar, sin desacoplar nada.

## Consecuencias aceptadas

- **Dos formas de escribir en el sistema**, una sincrónica y otra por eventos.
  Hay que poder explicar por qué, y es lo que dice este ADR.
- **La modificación escribe un valor absoluto.** Dos administradores
  simultáneos: gana el último. El lock evita perder el descuento de una reserva
  concurrente, no la intención del otro administrador. Para eso haría falta un
  ajuste relativo (`+5`) o un control de versión optimista; no se agrega porque
  el ABM lo usa una persona por vez.
- **La baja es estricta:** con historial no se puede borrar. Es a propósito —el
  historial no se borra en cascada— pero obliga a borrar las reservas a mano si
  de verdad se quiere eliminar el SKU.
- **Sin paginación en las consultas de stock**, porque no se agregó un listado:
  el ABM opera de a un SKU.

## Con qué lo medimos

- 16 tests en `internal/service` (varios con subcasos): alta, alta repetida,
  validaciones, que la modificación abre una transacción, la baja con reservas y
  la baja limpia.
- 14 tests en `internal/handler`: que un cuerpo inválido no baja de capa, la
  traducción de cada error a su `code` y que las tres rutas exigen API key.
- 4 casos de integración contra PostgreSQL real en
  [`abm_integration_test.go`](../../services/stock-service/internal/repository/abm_integration_test.go):
  el alta repetida devuelve el error traducido, la modificación **no toca
  `reservado`** (se reserva primero y se verifica que siga en 4), la baja limpia
  borra la fila y la baja de un SKU con una reserva histórica `CANCELADA` la
  rechaza la foreign key.

**Pendiente de medir:** la latencia del ABM. La de la reserva está medida en
[ADR-004](ADR-004-consistencia-y-concurrencia.md) y el ABM hace el mismo trabajo
(un `FOR UPDATE` y un `UPDATE`), así que se espera el mismo orden.

## Qué nos haría cambiar de idea

- Si otro servicio empezara a mostrar nuestro stock, habría una vista derivada
  que invalidar y el evento pasaría a tener sentido.
- Si el ABM lo usaran varios administradores a la vez, o un sistema externo, haría
  falta ajuste relativo o control de versión optimista para no perder cambios.
- Si hubiera que borrar SKUs con historial, el borrado real se cambia por una
  baja lógica, y entonces hay que filtrar en las consultas y decidir qué pasa con
  las reservas de un SKU inactivo.

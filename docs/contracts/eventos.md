# Eventos de dominio (mensajería interna)

Contrato de los eventos que viajan por RabbitMQ entre nuestros servicios. A
diferencia de [`openapi.yaml`](openapi.yaml), **no es una capacidad para otros
grupos**: es el acuerdo entre quien publica y quien consume dentro del sistema.
La decisión está en [ADR-005](../adr/ADR-005-comunicacion.md).

El código que lo implementa está en [`pkg/mensajeria`](../../pkg/mensajeria/):
los tipos de Go, la topología y el publicador. **Quien consume usa ese mismo
paquete**: así las colas se declaran con los mismos argumentos de los dos lados.

| Evento | Publica | Consume | Estado |
|---|---|---|---|
| [`ListaPreciosActualizada`](#listapreciosactualizada-v1) v1 | `import-service` (la importación de FAV **y** el ABM de catálogo) | `proveedores-service` | implementado |

El mismo evento tiene **dos productores, los dos en `import-service`**: la
sincronización con FAV y el ABM de proveedores y productos
([ADR-015](../adr/ADR-015-abm-catalogo.md)). Se distinguen por `motivo`. Es a
propósito: el consumidor no tiene que saber si el cambio lo trajo una
sincronización automática o una persona por la API, y así la cola es el único
camino por el que se escribe el catálogo.

**`StockBajoMinimo` se retiró** (06/11). Estaba propuesto para que `stock-service`
se avisara a sí mismo que un producto cayó bajo el mínimo. Al implementar HU-14 la
orden de reposición se crea de forma **síncrona**, dentro del mismo ciclo que
detecta el faltante ([ADR-005](../adr/ADR-005-comunicacion.md)): el publicador y el
consumidor habrían sido el mismo servicio, así que la mensajería solo agregaba un
intermediario y una cola más que operar, sin desacoplar nada. El requisito de la
consigna de un evento **publicado y consumido** lo cubre `ListaPreciosActualizada`.

## Sobre común

Todo evento va dentro del mismo sobre JSON:

| Campo | Tipo | Para qué |
|---|---|---|
| `evento_id` | UUID v4 (texto) | **Deduplicar.** La entrega es *al menos una vez*: el mismo evento puede llegar dos veces. |
| `tipo` | texto | Nombre del evento, por ejemplo `ListaPreciosActualizada`. |
| `version` | entero ≥ 1 | Versión del formato de `datos`. Un cambio incompatible sube la versión. |
| `ocurrido_en` | fecha RFC 3339 en UTC | Cuándo pasó. |
| `traceparent` | texto W3C (opcional) | Para que el consumidor continúe la misma traza en Jaeger. |
| `request_id` | texto (opcional) | **Correlacionar los logs.** Es el `X-Request-ID` de la request que originó el evento; el consumidor lo pone en sus líneas de log, así un solo valor encuentra la del gateway, la del que publicó y la del que consumió ([ADR-011](../adr/ADR-011-observabilidad.md)). Va vacío cuando el evento nace de un ciclo de fondo que no se identificó. A diferencia del `traceparent`, no cambia en cada salto. |
| `datos` | objeto | Lo propio de cada evento. |

Propiedades del mensaje AMQP: `content_type: application/json`, `delivery_mode: 2`
(persistente), `message_id` = `evento_id` y `type` = `tipo`.

## Topología

```mermaid
flowchart LR
    imp[import-service] -- "lista_precios.actualizada" --> ex(("proveedores.eventos<br/>topic"))
    ex --> q["proveedores-service.lista-precios<br/>quorum · x-delivery-limit 3 · consumidor único"]
    q --> prov[proveedores-service]
    q -. "rechazado o 3 entregas fallidas" .-> dlx(("proveedores.eventos.dlx<br/>direct"))
    dlx --> dlq["proveedores-service.lista-precios.dlq"]
```

| Elemento | Nombre | Configuración |
|---|---|---|
| Exchange de eventos | `proveedores.eventos` | `topic`, durable |
| Clave de ruteo | `lista_precios.actualizada` | |
| Cola del consumidor | `proveedores-service.lista-precios` | quorum, durable; `x-delivery-limit: 3`; `x-single-active-consumer: true`; `x-dead-letter-exchange: proveedores.eventos.dlx`; `x-dead-letter-routing-key: proveedores-service.lista-precios.dlq` |
| Exchange de fallidos | `proveedores.eventos.dlx` | `direct`, durable |
| Cola de fallidos (DLQ) | `proveedores-service.lista-precios.dlq` | quorum, durable |

Los dos lados llaman a `mensajeria.DeclararTopologia` al conectarse. El que
publica también la declara para que **ningún evento se pierda si el consumidor
todavía no arrancó**: el mensaje espera en la cola.

### Orden con dos réplicas

Las dos réplicas de `proveedores-service` se suscriben a la misma cola. Con
`x-single-active-consumer: true` la cola le entrega a **una sola** y, si esa se
cae, pasa a la otra; el consumidor además pide de a un mensaje (prefetch 1). Sin
esto, dos réplicas aplicarían en paralelo y un evento nuevo podría ganarle a uno
anterior. Como los eventos son deltas, descartar el viejo por `secuencia` perdería
sus cambios.

Dos consecuencias para operar:

- **Una cola declarada antes de este argumento no se puede redeclarar:** RabbitMQ
  contesta `PRECONDITION_FAILED`, el consumidor y el publicador lo loguean y
  reintentan, y no pasa ningún evento. Le pasa a un volumen `datos-rabbitmq` viejo.
  En desarrollo: `docker compose down -v`, que borra los datos **de este proyecto**
  (también MongoDB y PostgreSQL, y así la importación arranca de nuevo con un evento
  `completa`). Donde haya datos que conservar: vaciar antes la cola con el consumidor
  anterior, borrarla con
  `docker compose exec rabbitmq rabbitmqctl delete_queue proveedores-service.lista-precios`
  y reiniciar los dos servicios para que la vuelvan a declarar.
- **Esta cola rechaza `basic.get`:** el botón *Get messages* de la UI de RabbitMQ
  falla en la cola principal. En la DLQ funciona.

## `ListaPreciosActualizada` v1

Lo publica `import-service` cuando cambian las ofertas de un proveedor: porque
cambió el catálogo de un proveedor externo (hoy, FAV) o porque alguien usó el
ABM. Trae **solo lo que cambió** respecto del evento anterior del mismo
proveedor, salvo cuando `completa` es `true`.

| Campo de `datos` | Tipo | Qué es |
|---|---|---|
| `proveedor` | `{id, codigo, nombre, cuit?}` | El proveedor dueño de las ofertas. FAV es el `id` 11 (lo crea la migración `003_proveedor_fav.sql` de `proveedores-service`). Con `nombre` o `cuit`, el consumidor da de alta la fila del proveedor si no existe: es lo que permite que el ABM cree proveedores, que antes solo entraban por las migraciones. Los que crea el ABM se numeran desde 1000. |
| `importacion_id` | texto | Id de la importación en MongoDB, para rastrear de dónde salió. Va vacío en los eventos del ABM, que no nacen de una importación. |
| `secuencia` | entero | Crece con cada evento del mismo proveedor (1, 2, 3…). |
| `motivo` | `sincronizacion`, `catalogo_vencido` o `abm` | `catalogo_vencido`: el proveedor lleva más de 24 h sin poder sincronizarse y se retiran todas sus ofertas ([ADR-009](../adr/ADR-009-consumo-proveedor.md)). `abm`: lo pidió una persona por la API del catálogo ([ADR-015](../adr/ADR-015-abm-catalogo.md)). |
| `completa` | booleano | `true`: `ofertas` es el catálogo entero de ese proveedor y hay que borrar las suyas que no vengan en la lista. Pasa en la primera sincronización y después de un vencimiento. |
| `productos` | lista | Productos nuevos o con nombre, categoría o unidad cambiados. Mismas columnas que la tabla `productos`. |
| `ofertas` | lista | Ofertas nuevas o modificadas (o todas, si `completa`). Mismas columnas que la tabla `ofertas`, sin `proveedor_id`, que va en `proveedor.id`. |
| `bajas` | lista de SKU | Ofertas de este proveedor que hay que borrar. Nunca es `null`: si no hay, va `[]`. |
| `borrar_productos_sin_ofertas` | booleano (opcional) | Después de aplicar las bajas, borrar los productos tocados que hayan quedado **sin ninguna oferta de ningún proveedor**. Lo manda el ABM: una baja tiene que verse desaparecer del ranking y del índice. La importación de FAV **no** lo manda, porque ahí un producto sin ofertas sigue siendo parte del catálogo y vuelve en cuanto el proveedor lo repone. Quién decide es el consumidor y no el que publica: "no le queda ninguna oferta" depende de todos los proveedores. |
| `proveedor_baja` | booleano (opcional) | Retirar al proveedor: se borran todas sus ofertas, los productos que quedaron sin ninguna, su fila de `secuencias_proveedor` y su fila de `proveedores`. Va junto con `completa: true` y sin `ofertas`; un evento de baja **con** ofertas se rechaza. |

Ejemplo (segunda sincronización: cambió un precio, entró una variante y salió otra):

```json
{
  "evento_id": "6f1c2b8e-3d4a-4e5f-9a7b-1c2d3e4f5a6b",
  "tipo": "ListaPreciosActualizada",
  "version": 1,
  "ocurrido_en": "2026-11-04T15:05:00Z",
  "traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
  "datos": {
    "proveedor": {"id": 11, "codigo": "fav", "nombre": "FAV (tienda de ropa)"},
    "importacion_id": "9b2e4c1a-7d3f-4a8b-b6e5-0c1d2e3f4a5b",
    "secuencia": 2,
    "motivo": "sincronizacion",
    "completa": false,
    "productos": [
      {"sku": "FAV-var-buzo-canguro-verde-s", "nombre": "Buzo canguro · talle S · Verde", "categoria": "ropa-buzos", "unidad": "unidad"}
    ],
    "ofertas": [
      {"producto_sku": "FAV-var-buzo-canguro-verde-s", "precio_unitario": 38000, "descuento_pct": 0, "cantidad_minima_descuento": 0, "flete": 0, "stock_disponible": 4},
      {"producto_sku": "FAV-var-jean-mom-celeste-38", "precio_unitario": 39900, "descuento_pct": 0, "cantidad_minima_descuento": 0, "flete": 0, "stock_disponible": 0}
    ],
    "bajas": ["FAV-var-remera-basica-negra-xl"]
  }
}
```

### Ejemplos del ABM

Modificar el precio de un producto (`PUT /api/v1/catalogo/proveedores/andes/productos/PAN-450W-MONO`):

```json
{
  "proveedor": {"id": 1000, "codigo": "andes", "nombre": "Andes Solar SRL", "cuit": "30-71234567-9"},
  "secuencia": 4,
  "motivo": "abm",
  "completa": false,
  "productos": [
    {"sku": "PAN-450W-MONO", "nombre": "Panel 450W monocristalino", "categoria": "paneles", "unidad": "unidad"}
  ],
  "ofertas": [
    {"producto_sku": "PAN-450W-MONO", "precio_unitario": 95000, "descuento_pct": 5, "cantidad_minima_descuento": 10, "flete": 0, "stock_disponible": 40}
  ],
  "bajas": []
}
```

Dar de baja ese producto del catálogo del proveedor:

```json
{
  "proveedor": {"id": 1000, "codigo": "andes", "nombre": "Andes Solar SRL", "cuit": "30-71234567-9"},
  "secuencia": 5,
  "motivo": "abm",
  "completa": false,
  "productos": [],
  "ofertas": [],
  "bajas": ["PAN-450W-MONO"],
  "borrar_productos_sin_ofertas": true
}
```

Dar de baja al proveedor entero:

```json
{
  "proveedor": {"id": 1000, "codigo": "andes", "nombre": "Andes Solar SRL", "cuit": "30-71234567-9"},
  "secuencia": 6,
  "motivo": "abm",
  "completa": true,
  "productos": [],
  "ofertas": [],
  "bajas": [],
  "proveedor_baja": true,
  "borrar_productos_sin_ofertas": true
}
```

### Qué se reintenta y qué va directo a la cola de fallidos

| Caso | Qué hace el consumidor |
|---|---|
| Sobre ilegible, tipo o versión desconocidos, datos que no se pueden leer | **DLQ sin reintento.** No mejora con el tiempo. |
| Datos fuera de rango (precio negativo, descuento > 100, SKU vacío, baja de proveedor con ofertas) | **DLQ sin reintento.** |
| La base rechaza el cambio por una restricción: nombre o CUIT repetidos (`23505`), una referencia que no existe (`23503`), un `CHECK` (`23514`) | **DLQ sin reintento.** Es un evento mal armado, no una falla transitoria; reintentarlo tres veces no lo arregla y, mientras tanto, la cola no avanza (prefetch 1). |
| PostgreSQL no responde, o cualquier otro error | **Se reintenta**: `Nack` con reencole, esperando `intento × 5 s`, y a la tercera entrega fallida va a la DLQ. |
| Duplicado (`evento_id` ya procesado) o secuencia menor o igual a la última aplicada | **`Ack` sin aplicar nada.** |

### Cómo traduce import-service a FAV

| Campo nuestro | Valor | Por qué ([ADR-009](../adr/ADR-009-consumo-proveedor.md)) |
|---|---|---|
| `sku` | `FAV-` + `varianteId` | Cada variante (talle y color) es un producto nuestro. |
| `nombre` | `<producto> · talle <talle> · <color>` | |
| `categoria` | `ropa-` + categoría de FAV | Separa los rubros para filtrar en la búsqueda. |
| `precio_unitario` | `variante.precio`, a centavos | Ya trae la promoción aplicada. |
| `descuento_pct`, `cantidad_minima_descuento` | 0 | FAV no tiene descuento por volumen. |
| `flete` | `FAV_FLETE` (0 por defecto) | Su contrato no lo informa. |
| `stock_disponible` | el real de `GET /v1/disponibilidad` | Su catálogo no informa stock, pero su contrato 1.2.0 agregó esa consulta y de ahí sale el dato. Una variante que FAV no informa queda en **0** y su oferta no entra al ranking. Si la consulta está apagada o falla, se usa un tope fijo de 10 ([ADR-009](../adr/ADR-009-consumo-proveedor.md)). |

## Qué tiene que hacer el consumidor (`proveedores-service`)

1. **Leer el sobre** con `mensajeria.LeerSobre`. Si devuelve `ErrSobreInvalido`
   (no es JSON, faltan campos), el mensaje no se va a poder procesar nunca:
   `Nack(false, false)` y va directo a la DLQ, sin reintentos.
2. **Deduplicar por `evento_id`**: registrarlo en una tabla `eventos_procesados`
   **en la misma transacción** que aplica los cambios. Si ya estaba, `Ack` y nada más.
3. **Descartar lo viejo por `secuencia`**: guardar la última secuencia aplicada por
   proveedor y no aplicar un evento con una secuencia menor o igual.
4. **Aplicar en una transacción**: *upsert* de `productos`, *upsert* de `ofertas`
   del proveedor, borrar las `bajas` y, si `completa`, borrar las ofertas del
   proveedor que no vinieron.
5. **Después del commit**: invalidar la caché de los SKU tocados
   ([ADR-007](../adr/ADR-007-cache.md)) y avisar que hay SKU por reindexar
   ([ADR-006](../adr/ADR-006-busqueda.md)). Recién ahí, `Ack`. Ninguna de las dos
   hace fallar al evento, que ya está aplicado: los SKU quedan en
   `skus_por_reindexar` **dentro de la transacción** del paso 4 y un ciclo los drena
   aunque Meilisearch esté caído, y si la invalidación no llega queda el TTL.
6. **Ante un error transitorio** (la base no responde): `Nack(false, true)`, después
   de esperar 5 s la primera vez y 10 s la segunda, para que un corte breve de la base
   no gaste las entregas. Mientras tanto la cola no avanza (prefetch 1), y eso mantiene el
   orden. **La tercera entrega fallida** la manda a la DLQ el consumidor, con
   `Nack(false, false)`, leyendo el `x-delivery-count` del mensaje: la cola sola
   recién la descartaría en la cuarta, porque `x-delivery-limit` cuenta devoluciones.

El tipo o la versión desconocidos y los datos que la base nunca aceptaría (sin
proveedor, secuencia o SKU; importes negativos) también van directo a la DLQ, como
el paso 1. Una oferta de un producto o proveedor que no existe falla por clave foránea,
se reintenta y termina en la DLQ.

**Limitaciones que se aceptan** ([ADR-005](../adr/ADR-005-comunicacion.md)):

- Si un evento agota sus entregas va a la DLQ y los siguientes se aplican igual: lo
  que traía queda desfasado hasta que ese dato vuelva a cambiar o se reprocese.
- Si se pierde MongoDB y se conserva PostgreSQL, `import-service` vuelve a numerar
  desde 1 y el consumidor descarta todo por secuencia vieja. Para recuperarlo, en
  este orden: detener `import-service`, correr
  `DELETE FROM secuencias_proveedor WHERE proveedor_id = 11` y volver a arrancarlo.
  El orden importa: si el evento `completa` de la secuencia 1 llega antes del `DELETE`,
  se descarta y queda registrado en `eventos_procesados`, y el `DELETE` solo no
  recupera ese catálogo.
- `eventos_procesados` no se purga: crece una fila por evento, unas 288 por día como
  máximo con el intervalo de 5 min.

Retraso aceptable entre la publicación y el efecto: **menos de 5 s** en
condiciones normales (ADR-005).

## Garantías del lado que publica

- **No se pierde un evento aunque RabbitMQ esté caído.** El evento se guarda en
  MongoDB en el mismo documento que la importación (*outbox*: una escritura de un
  documento es atómica). Un ciclo cada 15 s publica lo pendiente.
- **Publicación confirmada.** Un evento se marca como publicado solo cuando el
  broker lo confirma (*publisher confirms*) y no lo devolvió por falta de cola
  (se publica con `mandatory`). Si la confirmación no llega, se reintenta, y por
  eso el consumidor tiene que deduplicar.
- **En orden.** Los pendientes se publican por `secuencia` ascendente y la
  publicación se detiene en el primero que falla.

Esto está probado contra un RabbitMQ real en
[`services/import-service/internal/integracion/`](../../services/import-service/internal/integracion/):
confirmación, mensaje rechazado a la DLQ, DLQ tras el límite de entregas y mensaje sin cola que no cuenta como publicado.

## Pruebas del consumidor

Contra RabbitMQ y PostgreSQL reales, en
[`services/proveedores-service/internal/adapters/rabbitmq/`](../../services/proveedores-service/internal/adapters/rabbitmq/)
y [`.../adapters/postgres/`](../../services/proveedores-service/internal/adapters/postgres/):
evento nuevo, duplicado, secuencia vieja, baja, `completa` (también vacía, el caso de
`catalogo_vencido`), rollback completo si algo falla, basura directo a la DLQ, base
caída con exactamente 3 entregas antes de la DLQ, dos consumidores en orden con
relevo al caer el activo, reconexión y cola vieja sin consumidor único.

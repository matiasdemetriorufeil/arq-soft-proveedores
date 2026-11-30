# ADR-015 — El ABM del catálogo escribe en MongoDB y avisa por la cola

- **Estado:** aceptado e implementado
- **Fecha:** 2026-11-30
- **Entrega:** final (04/12)
- **Decisión de la consigna:** D2 (comunicación entre servicios) y D3 (persistencia), aplicadas a la escritura del catálogo. Qué servicio es dueño de la escritura, por qué viaja por el broker en lugar de escribir la base del otro servicio, y cómo se mantiene la consistencia entre la fuente de verdad, la caché y el índice.

## Contexto

Hasta la Entrega 3 el catálogo no se podía cambiar por API. Los proveedores
propios y sus ofertas entraban **solo por el seed** de las migraciones de
`proveedores-service` (`002_seed.sql`: 10 proveedores, ~30 productos, ~200
ofertas) y los de FAV **solo por la importación**. Para incorporar un proveedor
había que editar un `.sql` y reconstruir la base.

En la presentación grupal del 13/11 el profesor marcó que falta un ABM de
proveedores y productos, y que tiene que servir para **demostrar que la cola
funciona**: cada alta, baja y modificación tiene que viajar por RabbitMQ y verse
en el ranking, en la caché (Redis) y en el índice (Meilisearch). Lo planteó "en
Mongo", que es donde `import-service` guarda sus importaciones.

Lo que condiciona la decisión:

- **Cada servicio es dueño de su base** ([ADR-003](ADR-003-persistencia.md)):
  `proveedores-service` tiene su PostgreSQL con su propio usuario, y nadie más
  escribe ahí.
- La propagación a Redis y Meilisearch **ya existe y cuelga del consumidor de
  eventos**: invalidar la caché y registrar el SKU por reindexar pasan cuando se
  aplica un `ListaPreciosActualizada`.
- **MongoDB corre en un nodo**, sin réplica: no hay transacciones entre
  documentos. El outbox de la importación existe por eso, embebido en el mismo
  documento.

## Opciones evaluadas

1. **ABM en `proveedores-service`, escribiendo PostgreSQL directo.** Lo más
   corto: un `INSERT` y listo. Pero hay que invalidar Redis y reindexar
   Meilisearch desde el handler, duplicando lo que ya hace el consumidor, y la
   cola queda afuera del camino. No demuestra nada de lo que hay que demostrar.
2. **ABM en `proveedores-service`, publicando el evento para sí mismo.** La
   escritura va a PostgreSQL y además se publica el evento para disparar la
   invalidación y el reindexado. El publicador y el consumidor serían el mismo
   servicio: la cola no desacopla nada, solo agrega un intermediario. Es el mismo
   argumento por el que se retiró `StockBajoMinimo`
   ([ADR-005](ADR-005-comunicacion.md)). Y MongoDB no participa.
3. **ABM en `import-service`, escribiendo MongoDB y publicando el evento.** El
   catálogo escrito a mano entra por el mismo camino que el importado: documento
   en Mongo → outbox → RabbitMQ → `proveedores-service` lo aplica en PostgreSQL,
   invalida Redis y reindexa. Dos servicios distintos de los dos lados de la
   cola.

## Qué elegimos

La opción 3. `import-service` pasa a ser dueño del catálogo además de la
importación: el paquete nuevo [`internal/catalogo`](../../services/import-service/internal/catalogo/catalogo.go)
con su adaptador de Mongo y su API HTTP.

| Método y ruta | Operación |
|---|---|
| `POST /api/v1/catalogo/proveedores` | alta de proveedor, con sus productos opcionales |
| `PUT /api/v1/catalogo/proveedores/{codigo}` | modifica nombre o CUIT |
| `DELETE /api/v1/catalogo/proveedores/{codigo}` | baja del proveedor y de todo su catálogo |
| `PUT /api/v1/catalogo/proveedores/{codigo}/productos/{sku}` | alta o modificación de un producto y su oferta |
| `DELETE /api/v1/catalogo/proveedores/{codigo}/productos/{sku}` | baja del producto en ese proveedor |
| `GET /api/v1/catalogo/proveedores[/{codigo}]` | el estado guardado en MongoDB |

Detalles de la decisión:

- **Un documento por operación** en la colección `catalogo_cambios`, con el
  evento embebido (outbox) y el estado del proveedor que quedó después. Sin
  transacciones entre documentos, el cambio y su evento se escriben juntos o no
  se escribe ninguno. El estado vigente de un proveedor es su documento de mayor
  `secuencia`, y queda el historial completo del ABM: de cada evento se puede
  mostrar el documento que lo generó.
- **El evento es el mismo `ListaPreciosActualizada` v1**, con `motivo: "abm"` y
  campos opcionales nuevos: `proveedor.cuit`, `proveedor_baja` y
  `borrar_productos_sin_ofertas`. No se sube la versión porque los campos son
  aditivos y los dos lados se despliegan juntos.
- **La respuesta es `202`** con `evento_id`, `secuencia` y `publicado`: el cambio
  quedó guardado, pero que se vea en el ranking depende de que el consumidor
  aplique el evento. Si el broker no está, la operación igual queda hecha
  (`publicado: false`) y el ciclo de outbox de 15 s lo publica después.
- **Quién borra un producto lo decide el consumidor.** El ABM manda
  `borrar_productos_sin_ofertas` y `proveedores-service` borra los productos
  tocados que quedaron sin ninguna oferta, con un `NOT EXISTS`. "No le queda
  ninguna oferta" depende de todos los proveedores, y el único que los ve a todos
  es él.
- **El catálogo de FAV no se edita a mano:** `409 PROVEEDOR_GESTIONADO`. Su
  catálogo lo gobierna la importación y la sincronización siguiente (5 min)
  revertiría el cambio. Así cada proveedor tiene un solo escritor y las
  secuencias no se pisan: las de FAV viven en `importaciones` y las del ABM en
  `catalogo_cambios`, y ningún proveedor está en las dos.
- **Los proveedores del ABM se numeran desde 1000**, para no chocar con los 11
  del seed. Un alta puede declarar un `id` explícito: es la forma de tomar el
  gobierno de un proveedor que ya existe en PostgreSQL (por ejemplo, el 1 del
  seed) y poder modificarle precios desde el ABM.
- **El nombre y el CUIT se validan en el ABM**, antes de publicar. En PostgreSQL
  son `UNIQUE`: si no se chequearan, el evento se publicaría, la transacción del
  consumidor fallaría y el cambio terminaría en la cola de fallidos después de
  que el cliente ya recibió su `202`.
- **Una violación de restricción va directo a la DLQ.** El adaptador de Postgres
  envuelve `23505`, `23503` y `23514` en `ports.ErrCambioRechazado` y el
  consumidor lo manda a la cola de fallidos sin reintentar: no mejora con el
  tiempo, y mientras se reintenta la cola no avanza (prefetch 1).

## Por qué

El requisito no era "poder editar el catálogo", era **demostrar que la cola
funciona**. En las opciones 1 y 2 el broker es decoración: el mismo servicio
escribe y reacciona. En la 3, el ABM y el que aplica el cambio son dos servicios
distintos, con dos bases distintas, y la cola es el único camino entre ellos.

Lo segundo es que no agrega un mecanismo nuevo: reusa el que ya estaba probado.
La invalidación de Redis, el registro en `skus_por_reindexar` dentro de la misma
transacción, la deduplicación por `evento_id` y el orden por `secuencia` ya
existían para la importación. Un ABM que escribiera PostgreSQL directo tendría
que reimplementar todo eso en el handler, y sería la segunda implementación de la
misma regla.

Y lo tercero: respeta que cada servicio es dueño de su base
([ADR-003](ADR-003-persistencia.md)). `import-service` nunca abre una conexión a
la base de `proveedores-service`.

## Consecuencias aceptadas

- **El nombre del servicio queda corto.** `import-service` ya no solo importa:
  es el dueño del catálogo. No se renombra ahora porque tocaría el compose, los
  Dockerfile, las variables y el CI a cuatro días del final; queda anotado.
- **La escritura es asíncrona de punta a punta.** Entre el `202` y ver el cambio
  en el ranking pasa el tiempo del consumidor (en la demo, menos de un segundo);
  hasta el índice, hasta 2 s más por el ciclo del indexador. Un cliente que
  escribe y lee de inmediato puede leer lo viejo. Es el mismo retraso que ya
  tenía la importación.
- **El catálogo vive en dos lados:** Mongo tiene lo que declaró el ABM, PostgreSQL
  lo que se aplicó. Si un evento queda en la DLQ, las dos vistas difieren hasta
  que alguien lo mire. Mitigado con la validación previa (lo que el consumidor
  rechazaría se rechaza antes con un 4xx) y con que la DLQ es inspeccionable.
- **El ABM no conoce el seed.** Un proveedor del seed no aparece en
  `GET /api/v1/catalogo/proveedores` hasta que un alta lo declare con su `id`.
  Declararlo mal (un `id` de otro proveedor) le cambiaría el nombre al otro: es
  una API de administración y se asume.
- **La baja del proveedor borra su fila de `secuencias_proveedor`**, porque la
  referencia. Un evento viejo que llegara después de la baja, y que nunca se
  hubiera visto, se aplicaría. La deduplicación por `evento_id` cubre los
  reintentos, que es el caso real; el orden lo garantizan el outbox por
  `secuencia`, el consumidor único y el prefetch 1.
- **No hay ABM de los productos de FAV.** Es la contracara de tener un solo
  escritor por proveedor.

## Con qué lo medimos

- Tests unitarios del ABM con dobles: 18 tests —varios con subcasos— en
  [`internal/catalogo`](../../services/import-service/internal/catalogo/catalogo_test.go)
  (alta, modificación, baja, idempotencia del `PUT`, secuencias por proveedor,
  rechazos, outbox sin broker) y 8 del adaptador HTTP, incluida la traducción de
  cada error de negocio a su `code` y que el ABM exige API key en las seis rutas.
- Integración contra MongoDB real (testcontainers):
  [`catalogo_integration_test.go`](../../services/import-service/internal/adapters/mongo/catalogo_integration_test.go)
  — el estado vigente es el de mayor secuencia, dos cambios con la misma
  secuencia no entran (índice único), el outbox sale ordenado.
- Integración contra PostgreSQL real:
  [`abm_integration_test.go`](../../services/proveedores-service/internal/adapters/postgres/abm_integration_test.go)
  — el alta crea el proveedor, la baja borra el producto que quedó sin ofertas y
  **no** borra el que otro proveedor sigue ofreciendo, la baja del proveedor se
  lleva su secuencia, y un nombre repetido devuelve `ErrCambioRechazado`.
- Demo de punta a punta medida con `scripts/demo-final.sh`: el mismo
  `X-Request-ID` aparece en las líneas de los cuatro servicios y el cambio se ve
  en el ranking, en Redis y en Meilisearch.

**Pendiente de medir:** el retraso entre el `202` y el cambio visible en el
ranking, con el reloj del script de demo. La estimación de
[ADR-005](ADR-005-comunicacion.md) (menos de 5 s) tampoco está medida.

## Qué nos haría cambiar de idea

- Si el ABM pasara a ser la forma principal de cargar el catálogo y la
  importación la excepción, el servicio se renombra y el paquete `sincronizacion`
  pasa a ser un adaptador más del catálogo.
- Si hiciera falta editar el catálogo de FAV a mano, habría que decidir quién
  gana entre la importación y la edición (por ejemplo, marcando las ofertas
  editadas para que la sincronización no las toque). Hoy no hace falta y la regla
  simple es mejor.
- Si un cliente necesitara leer su propio cambio inmediatamente, el `202` no
  alcanza: habría que devolver el estado aplicado, y eso implica que el ABM
  espere al consumidor o que lea de PostgreSQL, rompiendo el dueño único de la
  base.

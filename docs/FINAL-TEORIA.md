# Repaso teórico para el final (4/12)

El profesor avisó que el final es **más teórico** y adelantó cinco temas. Para
cada uno: la teoría en dos párrafos, dónde está en **nuestro** código, y las
preguntas que es razonable que caigan. La regla para contestar: *teoría + el
archivo nuestro donde se ve*. Una respuesta solo teórica suena leída.

> **Qué está en otro lado y no se repite acá.** Hay una guía de estudio aparte,
> fuera del repo (`GUIA-DEFENSA-ARQUITECTURA.md`, en la carpeta de la materia),
> con lo que este documento no cubre a propósito para no tener dos versiones de
> lo mismo:
>
> - **"Qué es cada tecnología y por qué la usamos"** — RabbitMQ, Redis, las
>   bases y el buscador en profundidad, con alternativas descartadas: su Parte 4,
>   y las preguntas difíciles de cada una en su Parte 7.
> - **El glosario** y el guion de la presentación oral por etapas.
> - **Los ADR-001 a ADR-014** uno por uno.
>
> Esa guía es del commit `f6c98c4`, o sea **anterior** al ABM y a la correlación;
> su Parte 9 dice qué quedó desactualizado. Lo de acá y lo del
> [mapa de código](FINAL-MAPA-CODIGO.md) sí está al día.

Índice:

1. [Arquitectura hexagonal y en capas](#1-arquitectura-hexagonal-y-en-capas)
2. [Trazabilidad con logs correlacionados](#2-trazabilidad-con-logs-correlacionados)
3. [ABM de proveedores y productos](#3-abm-de-proveedores-y-productos)
4. [Manejo de errores](#4-manejo-de-errores)
5. [Qué se reintenta, timeouts y DLQ](#5-qué-se-reintenta-timeouts-y-dlq)

---

## 1. Arquitectura hexagonal y en capas

**La decisión está en [ADR-002](adr/ADR-002-arquitectura-interna.md).** Los dos
patrones conviven en el TP **a propósito**, porque la consigna pide dos patrones
internos reconocibles y los de sistema (API Gateway, Event-Driven) no cuentan
para eso.

### La teoría, corta

**En capas:** el código se parte en capas horizontales y la dependencia va en un
solo sentido, de arriba hacia abajo. Típico: presentación → negocio → datos. Lo
que gana es que es obvia de leer y de ubicar: cualquiera sabe dónde buscar el
SQL. Lo que pierde es que la capa de abajo manda en los tipos: si la de datos
usa el ORM, la de negocio termina hablando del ORM.

**Hexagonal (puertos y adaptadores):** el núcleo de dominio no depende de nada
externo; define **puertos** (interfaces) de lo que necesita, y los
**adaptadores** los implementan. La dependencia apunta siempre **hacia adentro**:
los adaptadores conocen los puertos, el dominio no conoce a nadie. Lo que gana es
que el dominio se prueba sin infraestructura y que agregar una fuente nueva no lo
toca. Lo que pierde es indirección: una interfaz por cosa, y a veces el adaptador
traduce tipos que casi se repiten.

No son opuestos. Hexagonal es una forma de ordenar las dependencias; en capas es
una forma de ordenar las responsabilidades. Lo que cambia es **quién manda en los
tipos**.

### Cómo está en el TP

| | `proveedores-service` | `stock-service` |
|---|---|---|
| Patrón | **hexagonal** | **en capas** |
| Estructura | `internal/domain`, `internal/ports`, `internal/adapters/{http,postgres,redis,meilisearch,rabbitmq}` | `internal/handler` → `internal/service` → `internal/repository` |
| Regla de dependencia | `adapters → ports → domain` | un solo sentido, hacia abajo |
| Cómo se verifica | `go list -deps ./internal/domain` no muestra ninguna dependencia externa: solo la biblioteca estándar | `go list -deps ./internal/service` no muestra ningún paquete de `jackc/pgx` |
| Dónde se arma todo | `cmd/server/main.go` | `cmd/server/main.go` |

**Por qué hexagonal en `proveedores-service`:** su riesgo está en una **regla de
negocio** —el costo total con descuento y flete, y el ranking por costo— que hay
que poder probar sin infraestructura y que tiene que seguir funcionando igual
mientras le aparecen fuentes nuevas. Y le aparecieron: una caché (Redis), un
índice de búsqueda (Meilisearch), un catálogo externo (FAV), un consumidor de
eventos y ahora el ABM. Cada una entró como un adaptador nuevo **sin tocar
`internal/domain`**. El mejor ejemplo es la caché: `redis.Cache` **decora** el
mismo puerto `ports.OfertasRepo`, así que el dominio no sabe que existe.

**Por qué en capas en `stock-service`:** su riesgo no es un cálculo, es una
**transacción sin sobreventa**. Lo que hay que proteger es que el `SELECT … FOR
UPDATE` y el `UPDATE` pasen juntos y que nadie más escriba SQL. En capas eso se
ve de una: `repository` es el único que importa `pgx`. Y hay un detalle lindo
para contar: `service` es dueño del límite transaccional (`EnTransaccion`) pero
recibe un **tipo opaco** `repository.Tx`, con un método no exportado. Lo recibe y
lo vuelve a pasar; no puede ejecutar nada con él. Es cómo se logra que la capa de
negocio mande en el *cuándo* de la transacción sin poder escribir SQL.

**Números de ADR-002:** `domain` 100 % de cobertura y `adapters/http` 95,3 % en
`proveedores-service`; en `stock-service`, 85 casos de prueba con `service` en
78,2 % y `handler` en 72,4 %. Latencia 1–3 ms y un `503` a los 2 s con la base
caída.

### Preguntas probables

**¿Por qué no los dos iguales?** Porque el riesgo de cada uno es distinto, y
porque la consigna pide mostrar dos patrones. Si hubiera que unificar, el
candidato sería hexagonal en los dos: es el que más aporta cuando aparecen
fuentes nuevas. Pero en `stock-service` agregaría interfaces sin resolver ningún
problema que tenga hoy.

**¿La capa de servicio no debería ser el "dominio"?** En `stock-service`,
`service` tiene la regla (RN-13) y es lo más parecido a un dominio. La diferencia
con hexagonal es que **conoce los tipos de `repository`** (`repository.Stock`): si
mañana cambia la base, esos tipos cambian. En hexagonal el dominio define sus
propios tipos y el adaptador traduce.

**¿Dónde están los puertos y quién los define?** En `internal/ports`, y los
define **el que los necesita**, no el que los implementa. Eso es lo que invierte
la dependencia. `ports.OfertasRepo` existe porque el dominio necesita leer
ofertas; `postgres.Repo` se adapta a esa forma, no al revés.

**¿Un ejemplo concreto de que el dominio no se tocó?** El ABM del final: el
consumidor de eventos ahora da de alta proveedores y borra productos, y
`internal/domain` no cambió ni una línea. Lo que cambió fue el puerto
(`CambioListaPrecios` sumó campos) y el adaptador de PostgreSQL.

**Qué los haría cambiar de idea (está en el ADR):** si aparecieran escrituras
masivas, se evaluaría CQRS; si el ranking se fuera a SQL o a Meilisearch, el
dominio dejaría de ser el lugar del cálculo.

---

## 2. Trazabilidad con logs correlacionados

**La decisión está en [ADR-011](adr/ADR-011-observabilidad.md).** El guion
operativo, en [`observabilidad/README.md`](observabilidad/README.md).

### La teoría, corta

En un monolito, una operación es una línea de log. En microservicios es **una
línea por servicio**, en archivos distintos, y sin un identificador común no hay
forma de juntarlas. Correlacionar es propagar un identificador por todos los
saltos y emitirlo en cada línea.

Hay dos familias de identificadores y conviene no mezclarlas:

- **Id de correlación (`X-Request-ID`)**: lo resuelve el borde (el gateway), **no
  cambia en ningún salto** y se devuelve al cliente. Es el que una persona puede
  copiar y pegar, y el que le pedís a quien reporta un problema.
- **Traza distribuida (`traceparent` de W3C: `trace_id` + `span_id`)**: el
  `trace_id` es el mismo en toda la operación, pero el `span_id` **cambia en cada
  salto**, y eso es justamente lo que permite reconstruir el árbol de llamadas con
  tiempos. Es para una herramienta (Jaeger), no para una persona.

### Cómo está en el TP

Todo el id de correlación vive en un solo archivo:
[`pkg/observabilidad/correlacion.go`](../pkg/observabilidad/correlacion.go) — el
nombre del header, el contexto (`ConRequestID` / `RequestIDDe`), el generador (16
bytes al azar en hexadecimal), la validación de lo que viene de afuera (ASCII
imprimible, hasta 128 caracteres) y `TransporteConRequestID`.

**Tres mecanismos, y conviene nombrarlos así:**

1. **El logger lo agrega desde el contexto**, no cada llamada
   (`pkg/observabilidad/logger.go`): un `slog.Handler` que envuelve al JSON y,
   antes de escribir, lee `request_id`, `trace_id` y `span_id` del
   `context.Context`. La consecuencia buena es que también quedan correlacionadas
   las líneas de un **consumidor de eventos** o de un **ciclo de fondo**, donde no
   hay request de la que colgar un atributo. La consecuencia a vigilar es que solo
   funciona con los métodos que reciben contexto: `log.Info(...)` sale sin ids,
   `log.InfoContext(ctx, ...)` sale con ids.
2. **Por HTTP va en el transporte, no en cada cliente.**
   `TransporteConRequestID` es un `http.RoundTripper` que agrega el header a toda
   llamada saliente leyéndolo del contexto. Así ninguna llamada se puede olvidar
   de propagarlo. Es, para el id, lo que `otelhttp` hace con el `traceparent`.
3. **Por la cola va en el sobre del evento.** `pkg/mensajeria/sobre.go` tiene el
   campo `request_id`; quien publica lo saca de su contexto y el **consumidor lo
   pone en el contexto antes de abrir su span**. Sin ese último paso el id llegaba
   al sobre y moría ahí: era exactamente el agujero que había antes del final.

Los trabajos de fondo que no nacen de una request (los ciclos de reposición y de
pedidos, la sincronización, el outbox) **se generan un id propio por vuelta**. Sin
eso, las llamadas que salen de una vuelta no se pueden atar a la línea que las
originó.

**Cómo se demuestra en 20 segundos:** `bash scripts/demo-final.sh` manda todas
las llamadas con el mismo `X-Request-ID`, y el paso 3 cuenta las líneas por
servicio. De cualquiera de esas líneas se saca el `trace_id` y se pega en Jaeger.

### Preguntas probables

**¿Por qué dos identificadores y no uno?** Porque tienen públicos distintos. El
`trace_id` no sirve para dárselo a un cliente: cambia de forma con el proveedor
de trazas, y su `span_id` cambia en cada salto. El `X-Request-ID` no sirve para
armar el árbol de llamadas: no tiene jerarquía ni tiempos.

**¿Y si el cliente manda un `X-Request-ID` inventado o enorme?** Se valida: ASCII
imprimible sin espacios y hasta 128 caracteres. Si no pasa, el gateway genera uno
nuevo. Si se propagara basura, iría a los logs de los cuatro servicios.

**¿Por qué el logger y no un `With("request_id", ...)` por request?** Porque el
`With` solo cubre el camino de una request HTTP. El consumidor de eventos y los
ciclos de fondo no tienen request, y son justo donde más cuesta correlacionar.

**¿Cómo se continúa la traza del otro lado de la cola?** El sobre lleva el
`traceparent`; el consumidor lo extrae y abre su span como **hijo** del que
publicó. En Jaeger se ve una sola traza que cruza el broker.

**¿Qué falta?** Está en el ADR: las alertas no notifican a ningún lado, solo el
gateway expone métricas, Jaeger guarda las trazas en memoria y el muestreo es del
100 %, que no serviría en producción.

---

## 3. ABM de proveedores y productos

**La decisión está en [ADR-015](adr/ADR-015-abm-catalogo.md).** El contrato del
evento, en [`contracts/eventos.md`](contracts/eventos.md).

### El recorrido completo

```
PUT /api/v1/catalogo/proveedores/andes/productos/PAN-450W-MONO
  │  X-Request-ID: req-1
  ▼
api-gateway            API key → límite de tráfico → reenvía
  ▼
import-service         valida (nombre y CUIT únicos, importes, FAV no se toca)
  ├─ MongoDB           un documento por operación: estado nuevo + evento (outbox)
  └─ RabbitMQ          ListaPreciosActualizada, motivo=abm, secuencia+1
       │               exchange proveedores.eventos → cola quorum
       ▼
proveedores-service    consumidor (único activo, prefetch 1)
  ├─ dedup por evento_id + orden por secuencia
  ├─ UNA transacción en PostgreSQL:
  │    upsert proveedor → avanzar secuencia → upsert productos y ofertas
  │    → borrar bajas → borrar productos sin ofertas → registrar en
  │      skus_por_reindexar
  ├─ Redis: DEL ofertas:v1:<sku>        (best-effort; el TTL de 60 s es la red)
  ├─ avisar al indexador → Meilisearch  (lotes, cada 2 s)
  └─ Ack   (o → DLQ)

GET /recomendados → cache → PostgreSQL → domain.Rankear
GET /buscar       → Meilisearch
```

### Las cinco decisiones que hay que poder defender

1. **La escritura vive en `import-service`, del otro lado de la cola.** Si
   estuviera en `proveedores-service`, el mismo servicio escribiría y reaccionaría:
   la cola no desacoplaría nada y sería decoración. Es el mismo argumento por el
   que se **retiró** `StockBajoMinimo` (ADR-005): publicador y consumidor eran el
   mismo proceso.
2. **Un documento por operación, con el evento embebido.** MongoDB corre en un
   nodo, sin réplica: **no hay transacciones entre documentos**. Metiendo el evento
   en el mismo documento que el cambio, los dos se escriben juntos o no se escribe
   ninguno. Es el patrón **outbox**, y es el mismo que ya usaba la importación. De
   paso queda el historial completo del ABM.
3. **La respuesta es `202`.** El cambio está guardado y el evento publicado, pero
   el ranking depende de que el consumidor aplique el evento: es **consistencia
   eventual** y la respuesta lo dice, con `evento_id` y `secuencia` para seguirlo.
4. **Si el producto desaparece lo decide el consumidor.** El ABM manda
   `borrar_productos_sin_ofertas`; `proveedores-service` resuelve con un `NOT
   EXISTS` cuáles quedaron sin ninguna oferta. "Sin ofertas" depende de **todos**
   los proveedores, y el único que los ve a todos es él.
5. **El catálogo de FAV no se edita a mano** (`409 PROVEEDOR_GESTIONADO`): la
   sincronización de 5 minutos revertiría el cambio. **Un escritor por proveedor**
   es también lo que mantiene las secuencias limpias.

### Idempotencia y orden, que es lo que más preguntan

| Garantía | Cómo | Dónde |
|---|---|---|
| El mismo evento no se aplica dos veces | `INSERT` de `evento_id` en `eventos_procesados` **en la misma transacción** que el cambio; si ya estaba, se descarta | `postgres/lista_precios.go` |
| Un evento atrasado no pisa uno nuevo | `secuencias_proveedor` por proveedor: el `WHERE` del `ON CONFLICT DO UPDATE` no afecta ninguna fila si la secuencia no avanza | ídem |
| Los eventos de un proveedor se aplican en orden | outbox por `secuencia` ascendente, `x-single-active-consumer` en la cola y prefetch 1 | `sincronizacion` / `catalogo` + `pkg/mensajeria/topologia.go` |
| Un SKU no se pierde si Meilisearch está caído | `skus_por_reindexar` se escribe en la misma transacción; el indexador drena cada 2 s | `postgres/indexacion.go` |
| Repetir el `PUT` de un producto no rompe nada | es un upsert: mismo cuerpo, mismo estado final | `catalogo.GuardarProducto` |

### Preguntas probables

**¿Por qué no escribís PostgreSQL directo y listo?** Porque es la base de otro
servicio (ADR-003) y porque habría que reimplementar en el handler la
invalidación de la caché y el reindexado, que ya existen colgados del consumidor.
Serían dos implementaciones de la misma regla.

**¿Qué pasa si RabbitMQ está caído cuando doy de alta?** La operación **igual
queda hecha**: el documento se guarda con `publicado: false` y la respuesta dice
`publicado: false`. El ciclo de outbox reintenta cada 15 s. Es demostrable:
`docker compose stop rabbitmq`, alta, `start`, y a los 15 s aparece en el ranking.

**¿Y si el evento es inaplicable?** Si es un problema del evento (nombre
repetido, referencia que no existe) va **directo a la DLQ**, sin gastar las tres
entregas. Si es transitorio (base caída) se reintenta. Por eso el ABM valida
antes lo que puede: un `409` en la cara del cliente es mejor que un `202` seguido
de un evento muerto en la DLQ.

**¿Cómo lo numerás para no chocar con el seed?** Los del ABM arrancan en 1000;
el seed usa del 1 al 11. Y un alta puede declarar un `id` explícito, que es la
forma de tomar el gobierno de un proveedor que ya existe.

---

## 4. Manejo de errores

**Las decisiones están en [ADR-008](adr/ADR-008-contrato-propio.md) (el contrato)
y [ADR-010](adr/ADR-010-resiliencia.md) (qué pasa cuando algo falla).** La tabla
canónica de códigos está en [`contracts/README.md`](contracts/README.md).

### La teoría, corta

Un error de una API es parte de su contrato, igual que el camino feliz. Si cada
servicio inventa su forma, el cliente termina parseando texto. **RFC 9457**
(antes 7807) estandariza un cuerpo `application/problem+json` con `type`,
`title`, `status`, `detail` e `instance`, y permite **extensiones**.

La regla de oro: **decidir por `code` y por `status`, nunca por `detail`**. El
`detail` es para una persona y puede cambiar sin cambiar la versión del contrato;
el `code` es para la máquina. Y el `status` tiene que ser coherente con el `code`:
un 4xx dice "corregí la request", un 5xx dice "volvé a intentar".

### Cómo está en el TP

```json
{
  "type": "https://github.com/.../docs/contracts/README.md#STOCK_EN_USO",
  "title": "El stock está en uso",
  "status": 409,
  "detail": "el stock está en uso: 'PAN-450W-MONO' tiene 4 unidades reservadas",
  "code": "STOCK_EN_USO",
  "instance": "/api/v1/stock/productos/PAN-450W-MONO",
  "request_id": "45c4322bdb7e15ef109969397ee17e04"
}
```

Dos extensiones nuestras: **`code`** (lo que el cliente mira) y **`request_id`**
(lo que nos pasa cuando algo falla, y que une el error con nuestros logs). El
`type` apunta a un ancla del contrato, así que cada `code` tiene su sección
documentada.

**La traducción de errores pasa en un solo lugar por servicio.** Es el punto
arquitectónico, más que el formato: el dominio devuelve errores de negocio
(`ErrStockInsuficiente`, `ErrProductoNoEncontrado`, `ErrGestionado`) y **solo el
adaptador HTTP** sabe que existen los códigos de estado. En
`stock-service/internal/handler/handler.go` hay una única función
`escribirErrorDeNegocio` con un `switch` de `errors.Is`; si no reconoce el error,
el caso por defecto es **503** —porque un error desconocido es probablemente
infraestructura, y eso **sí** se puede reintentar— y lo loguea con el contexto.

Dos sutilezas que vale contar:

- **El gateway no reinterpreta los errores del servicio:** los pasa tal cual. Si
  los tradujera, habría dos lugares con la misma tabla.
- **El status se elige para el que va a reaccionar.** La firma HMAC inválida del
  webhook de FAV devuelve **401 y no 400** justamente para que FAV **no**
  reintente; y un fallo de base en ese mismo webhook devuelve **503** para que
  **sí** reintente. El `code` no solo informa: le dice al otro qué hacer.
- **`errors.Is` con un tipo que lleva datos:** `StockInsuficienteError` tiene el
  disponible y el solicitado, e implementa `Is(target)` para que
  `errors.Is(err, ErrStockInsuficiente)` sea verdadero. El handler decide el
  status por el centinela y saca el detalle del tipo concreto.

### Preguntas probables

**¿Por qué `code` si ya está `status`?** Porque un `status` se repite: tres cosas
distintas pueden ser 409. El `status` dice *qué familia de problema es*, el `code`
dice *cuál*.

**¿Qué `status` le pondrías a un alta de un SKU que ya existe?** 409, no 400. No
es que la request esté mal armada: está bien armada y choca con el estado actual.
Es `SKU_YA_EXISTE`.

**¿Y un 405?** No lo usamos: una ruta o un método que el gateway no expone da
**404 `RUTA_NO_ENCONTRADA`**, porque para un cliente de afuera no hay diferencia
entre "no existe" y "no te lo expongo", y así no filtramos qué rutas existen.

**¿Por qué 503 por defecto y no 500?** Porque el 503 dice "volvé a intentar" y el
500 no. Si el error es un desconocido, lo más probable es que sea la base o la red,
y queremos que el cliente reintente con espera.

---

## 5. Qué se reintenta, timeouts y DLQ

**[ADR-005](adr/ADR-005-comunicacion.md)** (timeouts y reintentos) y
**[ADR-010](adr/ADR-010-resiliencia.md)** (qué pasa si cada dependencia falla).

### La teoría, corta

Reintentar sirve cuando la falla es **transitoria** y la operación es **segura de
repetir**. Si la falla es permanente (un 404, un 401, un dato inválido), el
reintento solo gasta recursos y, peor, **ocupa la cola o el pool** mientras
tanto. Si la operación no es idempotente, el reintento puede duplicar un efecto.

Los timeouts tienen que **decrecer de afuera hacia adentro**: si el de adentro
fuera mayor, el de afuera cortaría primero y el trabajo de adentro seguiría
corriendo para nadie. Y un reintento sin espera creciente es una forma elegante
de tirar abajo al que ya está en problemas.

### La tabla del TP

| Salto | Timeout | Reintentos | Qué **no** se reintenta |
|---|---|---|---|
| consumidor → gateway (recomendado) | > 3 s | 2, con espera creciente | 4xx salvo `429` |
| gateway → `proveedores-service` | **3 s** | **1**, y solo en otra réplica si falló la conexión sin escribir | un timeout: va `504` directo |
| `proveedores-service` → PostgreSQL | **2 s** | ninguno → `503` | — |
| `stock-service` → `proveedores-service` | **1 s** | 2 (esperas de 100 y 300 ms + jitter) | 404, 401, y un `200` con `[]` |
| `stock-service` → FAV | **3 s** | 3 (0,5 / 1 / 2 s, respetando `Retry-After` hasta 30 s) | 401, 404, 409 y el resto de los 4xx |
| `import-service` → FAV | **3 s** | 3 | 401 (y no cuenta para el circuit breaker) |
| Redis | **50 ms** | ninguno: **falla abierta**, se lee PostgreSQL | — |
| Meilisearch | 10 s (escritura), 2 s (búsqueda) | el SKU queda en `skus_por_reindexar` y se reintenta cada 2 s | — |
| outbox → RabbitMQ | 5 s de confirmación | indefinidos, cada 15 s, **se corta en el primero que falla** para no desordenar | — |

**Por qué el jitter:** sin él, N clientes que fallan a la vez reintentan a la vez
y vuelven a tumbar al servicio que se estaba recuperando. El jitter desparrama los
reintentos.

**Por qué repetir la `Idempotency-Key` al reintentar hacia FAV:** porque el
reintento tiene que ser el *mismo* pedido, no uno nuevo. Si cambiara la clave,
dos reintentos podrían crear dos pedidos.

**Circuit breaker, y por qué solo hacia FAV:** tras 3 fallas seguidas se saltean
las llamadas por un rato (3,5 intervalos). Tiene sentido con un tercero del que
no sabemos nada; hacia nuestras propias réplicas el balanceador con sondeo de
salud ya cumple esa función.

### El consumidor de eventos: tres caminos

```
mensaje
  ├─ sobre ilegible / tipo o versión desconocidos / datos inválidos
  │     → Nack sin reencolar → DLQ            (no mejora con el tiempo)
  ├─ la base rechaza por una restricción (23505 / 23503 / 23514)
  │     → Nack sin reencolar → DLQ            (el evento está mal armado)
  ├─ duplicado o secuencia vieja
  │     → Ack sin aplicar nada                (idempotencia)
  └─ la base no responde
        → Nack con reencole, esperando intento × 5 s
        → a la tercera entrega fallida, DLQ
```

**Por qué una DLQ y no descartar:** un mensaje que no se puede procesar tiene
información (qué evento, de qué proveedor, por qué). Descartarlo pierde el cambio
en silencio; mandarlo a una cola aparte deja el sistema andando **y** la evidencia
para mirar después. Nuestra DLQ no tiene consumidor: se inspecciona a mano, y está
anotado como deuda.

**Por qué la espera entre entregas:** sin espera, las tres se gastan en
milisegundos y un corte de dos segundos de la base mandaría el evento a la DLQ.
Mientras se espera, la cola no avanza (prefetch 1), que es lo que mantiene el
orden.

**Detalle fino para lucirse:** la cola quorum tiene `x-delivery-limit: 3`, que
descartaría recién en la **cuarta** entrega. Como el contrato dice tres, el
consumidor mira `x-delivery-count` y en la tercera entrega fallida manda el
mensaje a la DLQ él mismo.

### Preguntas probables

**¿Por qué los timeouts decrecen hacia adentro?** Para que el trabajo que ya no
le importa a nadie no siga ocupando una conexión. Si PostgreSQL tuviera 5 s y el
gateway 3 s, el gateway contestaría `504` y la consulta seguiría corriendo.

**¿Qué pasa si Redis se cae?** Nada visible: el timeout de 50 ms vence, se lee
PostgreSQL y se sirve igual, un poco más lento. Es **falla abierta**, y se midió
en el Game Day ([POSTMORTEM.md](POSTMORTEM.md)).

**¿Reintentarías un `POST`?** Solo si es idempotente y lo sabés. Nuestra reserva
lo es, por la `Idempotency-Key`, pero el reintento lo decide **el cliente**, que
es el que tiene la clave: el gateway no reintenta el `POST` por su cuenta.

**¿Por qué un error de restricción va directo a la DLQ?** Porque es determinista:
tres entregas más van a fallar igual. Y durante esos reintentos la cola no avanza,
así que un evento mal armado le frenaría el catálogo a todos.

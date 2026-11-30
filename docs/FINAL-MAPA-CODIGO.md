# "Mostrame en el código dónde pasa esto"

Mapa de cada cosa que se puede afirmar en el final al archivo y la línea donde
está. Para abrir en la defensa y no buscar en vivo.

Para **disparar** en vivo lo que cada fila afirma:
[`scripts/disparar.sh`](../scripts/disparar.sh).

**Las líneas son del commit `db6a653`.** Si algo se movió, el comando que lo
vuelve a encontrar está en la columna de la derecha: `grep -n` sobre el símbolo
no envejece.

---

## 1. Trazabilidad: el mismo id en los cuatro servicios

| Qué afirmo | Dónde | Cómo lo vuelvo a encontrar |
|---|---|---|
| El id de correlación vive en **un solo** archivo compartido | [`pkg/observabilidad/correlacion.go`](../pkg/observabilidad/correlacion.go) | — |
| El nombre del header está una sola vez y los tres `problem.go` lo importan | `correlacion.go:20` | `grep -rn "HeaderRequestID"` |
| Se valida lo que viene de afuera (ASCII imprimible, ≤128) | `correlacion.go:58` | `grep -n "func RequestIDValido"` |
| Si no viene o no es válido, el gateway genera 32 hexadecimales | `api-gateway/internal/gateway/middleware.go:101-102` | `grep -n "NuevoRequestID"` |
| El id entra al `context.Context` y de ahí lo lee todo el mundo | `correlacion.go:31` y `middleware.go:117` | `grep -n "func ConRequestID"` |
| **El logger lo agrega solo**, leyendo el contexto: no hay un `With` por request | `pkg/observabilidad/logger.go:58` (`handlerTrazas.Handle`) | `grep -n "func (h \*handlerTrazas) Handle"` |
| Por eso también quedan correlacionados el consumidor y los ciclos de fondo | ídem: `Handle` recibe `ctx`, no una request | — |
| **Por HTTP va en el transporte**, no en cada cliente | `correlacion.go:82` y `:89` (`RoundTrip`) | `grep -rn "TransporteConRequestID"` |
| …y lo usan los clientes de stock (a proveedores y a FAV), import (a FAV) y el de Meilisearch | `stock-service/cmd/server/main.go`, `import-service/cmd/server/main.go`, `meilisearch/cliente.go` | `grep -rn "TransporteConRequestID" --include=*.go` |
| **Por la cola va en el sobre** del evento | `pkg/mensajeria/sobre.go:42` | `grep -n "RequestID string"` |
| Quien publica lo saca de su contexto y lo pasa por parámetro | `sobre.go:51` (`NuevoSobre`) y `catalogo.go:401` | `grep -n "func NuevoSobre"` |
| **El consumidor lo lee y lo pone en el contexto antes del span** ← esto es lo que faltaba | `rabbitmq/consumidor.go:153` | `grep -n "ConRequestID" services/proveedores-service/internal/adapters/rabbitmq/consumidor.go` |
| Los trabajos de fondo se generan un id propio por vuelta | `stock-service/cmd/server/main.go` (`conCorrelacionPropia`), `import-service/cmd/server/main.go` (`cicloSincronizacion`, `cicloOutbox`) | `grep -rn "conCorrelacionPropia\|ConRequestID(ctx, observabilidad.NuevoRequestID" ` |
| El id vuelve al cliente **también en los errores** | los tres `problem.go` ponen `RequestID` en el cuerpo | `grep -rn "RequestID:" --include=problem.go` |

**Si pide verlo corriendo:** `bash scripts/demo-final.sh`, paso 3.

---

## 2. Hexagonal y en capas

### `proveedores-service` — hexagonal

| Qué afirmo | Dónde |
|---|---|
| El dominio no depende de nada externo | `internal/domain/` (solo `oferta.go` y `ranking.go`) |
| La regla de negocio que justifica el patrón: costo total y ranking | `internal/domain/ranking.go:15` (`CostoTotal`), `:30` (`Rankear`) |
| El descuento aplica solo desde la cantidad mínima | `ranking.go:15-16` |
| El desempate es determinista (nombre y después id) | `ranking.go:30` en adelante |
| Los puertos los define **el que los necesita** | `internal/ports/repositorio.go` |
| La caché es un **decorador del mismo puerto**: el dominio no sabe que existe | `internal/adapters/redis/cache.go:70` (`OfertasPorProducto`) |
| Un adaptador nuevo no tocó el dominio: el ABM solo agregó campos al puerto | `ports/repositorio.go` (`CambioListaPrecios`) |
| **Cómo se prueba la regla de dependencia** | `go list -deps ./internal/domain` no muestra nada externo |

### `stock-service` — en capas

| Qué afirmo | Dónde |
|---|---|
| `repository` es el único que importa `pgx` | `internal/repository/repositorio.go` (encabezado del paquete) |
| `service` es dueño del límite transaccional | `repository.go:146` (`EnTransaccion`), llamado desde `service/stock.go:115` |
| …pero recibe un **tipo opaco** y no puede ejecutar SQL | `repository.go` (`type Tx interface { pgxTx() pgx.Tx }`) |
| El `FOR UPDATE` que evita la sobreventa | `repository.go:158` (`queryBloquearStock`), `:163` (`BloquearStock`) |
| La regla de la reserva (RN-13) | `service/stock.go:115` (`Reservar`) |
| **Cómo se prueba la regla de dependencia** | `go list -deps ./internal/service` no muestra `jackc/pgx` |

---

## 3. RabbitMQ

| Qué afirmo | Dónde |
|---|---|
| La topología está en **un** lugar y la declaran los dos lados | `pkg/mensajeria/topologia.go:66` (`DeclararTopologia`) |
| Exchange `topic` de eventos | `topologia.go:14` |
| Clave de ruteo | `topologia.go:18` |
| Cola del consumidor y DLQ | `topologia.go:21` y `:23` |
| Cola **quorum**, con `x-delivery-limit`, consumidor único y DLX | `topologia.go:46-49` |
| El enlace cola↔exchange por clave de ruteo | `topologia.go:83` (`QueueBind`) |
| **Publisher confirms** (`Confirm`) | `publicador.go:70` |
| **`mandatory`**: si no hay cola enlazada, el broker devuelve el mensaje | `publicador.go:109`, y el canal de devueltos en `:80` |
| Un mensaje devuelto **no** cuenta como publicado | `publicador.go:137` (`ErrSinRuta`) |
| El broker no confirma → error, no se marca publicado | `publicador.go:126-129` (`ErrSinConfirmar`) |
| **Prefetch 1**: de a un mensaje por vez | `consumidor.go:111` (`Qos(1, 0, false)`) |
| Ack / Nack como respuesta al broker | `consumidor.go:218` (`confirmar`), `:225` (`aFallidos`), `:236` (`reintentar`) |
| A la DLQ sin reintento: sobre o datos inválidos | `consumidor.go:144` y `:168` |
| A la DLQ sin reintento: la base rechaza por restricción | `consumidor.go:182` (`ports.ErrCambioRechazado`) |
| Reintento con espera creciente y corte en la tercera entrega | `consumidor.go:236` y `:258` (`entregasPrevias`, lee `x-delivery-count`) |
| **Outbox**: el evento se guarda con el cambio, en un documento | `catalogo/catalogo.go:401` (`aplicar`) y `mongo/catalogo.go:214` (`Guardar`) |
| El outbox publica por secuencia ascendente y se corta en el primer fallo | `catalogo.go:380` (`PublicarPendientes`), `sincronizador.go:308` |

---

## 4. Idempotencia y orden de los eventos

| Qué afirmo | Dónde |
|---|---|
| Deduplicación por `evento_id`, **en la misma transacción** que el cambio | `postgres/lista_precios.go:47` (SQL) y `:129` (se ejecuta primero) |
| Un evento atrasado se descarta por `secuencia` | `lista_precios.go:52` (el `WHERE` del `ON CONFLICT DO UPDATE`) y `:148` |
| Todo el cambio es **una** transacción | `lista_precios.go:126` (`pgx.BeginFunc`) |
| El SKU queda pendiente de indexar en esa misma transacción | `lista_precios.go:114` y `:207` |
| El proveedor se escribe **antes** de la secuencia (FK) | `lista_precios.go:143` antes de `:148` |
| Una violación de restricción se traduce a "no reintentar" | `lista_precios.go:32` (`comoRechazo`) |
| El orden con dos réplicas: consumidor único + prefetch 1 | `topologia.go:47` y `consumidor.go:111` |

---

## 5. ABM de proveedores y productos

| Qué afirmo | Dónde |
|---|---|
| El ABM vive en `import-service` y no toca PostgreSQL | [`internal/catalogo/catalogo.go`](../services/import-service/internal/catalogo/catalogo.go) (sus imports: ni `pgx` ni nada de proveedores) |
| Un documento por operación, con el evento embebido | `mongo/catalogo.go:23` (colección), `:214` (`Guardar`) |
| El estado vigente es el de mayor secuencia | `mongo/catalogo.go` (`UltimoCambio`, con `SetSort` descendente) |
| Índice único `(codigo, secuencia)`: dos cambios no comparten secuencia | `mongo/catalogo.go:46` |
| La respuesta es `202` con `evento_id` y `secuencia` | `http/catalogo.go` (`escribirResultado`) |
| Sin broker, el cambio igual queda hecho (`publicado: false`) | `catalogo.go:401` (el `publicar` que falla solo loguea) |
| El alta es un **delta**, no el catálogo entero | `catalogo.go:205` (no setea `Completa`) |
| La baja del proveedor sí es completa, y sin ofertas | `catalogo.go:289` |
| **Quién borra el producto lo decide el consumidor** | `catalogo.go:339` manda la bandera; `postgres/lista_precios.go:77` tiene el `NOT EXISTS` |
| FAV no se edita a mano | `catalogo.go` (`gestionado`), configurado en `import-service/cmd/server/main.go` |
| El nombre y el CUIT se validan antes de publicar (en PostgreSQL son `UNIQUE`) | `catalogo.go:479` (`libreElNombre`) |
| La baja se ve desaparecer del índice | `indexacion/indexador.go:131` (`drenar`), `:172` (`faltantes`), `meilisearch/cliente.go:219` (`BorrarDocumentos`) |
| El id del documento de Meilisearch es determinista | `meilisearch/cliente.go:206` (`idDeDocumento`) |

---

## 6. ABM de stock

| Qué afirmo | Dónde |
|---|---|
| Alta, modificación y baja, una función por operación | `service/stock.go:186`, `:205`, `:239` |
| `reservado` no es editable | `repository.go:230` (`InsertarStock` no lo recibe) y el `UPDATE` de `ActualizarStock` |
| La modificación bloquea la fila antes de escribir | `service/stock.go:205` llama a `BloquearStock` dentro de `EnTransaccion` |
| La baja se rechaza con unidades reservadas | `service/stock.go:239` (`st.Reservado > 0`) |
| …y también si la FK encuentra historial | `repository.go` (`BorrarStock` traduce `23503`) |
| Los dos códigos nuevos y su status | `handler/problem.go` (`SKU_YA_EXISTE`, `STOCK_EN_USO`) |
| **No** publica evento | `service/stock.go` no importa `pkg/mensajeria` |

---

## 7. Manejo de errores

| Qué afirmo | Dónde |
|---|---|
| `problem+json` (RFC 9457) con la extensión `code` | los cuatro `problem.go`: gateway, proveedores, stock, import |
| La traducción de errores de negocio a HTTP pasa en **un solo lugar** | `stock-service/internal/handler/handler.go:310` (`escribirErrorDeNegocio`) |
| Por defecto, 503: un error desconocido es probablemente infraestructura | ídem, el `default` del `switch` |
| El dominio no conoce códigos HTTP | `service/stock.go` devuelve `ErrStockInsuficiente`, `ErrParametroInvalido`… |
| Un error que lleva datos y además responde a `errors.Is` | `service/stock.go` (`StockInsuficienteError` con su método `Is`) |
| El gateway no reinterpreta los errores del servicio | `gateway/proxy.go` los pasa tal cual |
| El status se elige para el que va a reaccionar (firma mala = 401, para que FAV no reintente) | `stock-service/internal/handler/pedidos.go` |
| La tabla canónica de códigos | [`docs/contracts/README.md`](contracts/README.md) |

---

## 8. Gateway: autenticación, límite de tráfico, balanceo

| Qué afirmo | Dónde |
|---|---|
| Orden de los middlewares: observabilidad → auth → límite → upstream | `gateway/proxy.go` (`NuevoHandler`) |
| API key comparada en tiempo constante | `gateway/auth.go:93` (`subtle.ConstantTimeCompare`) |
| El gateway cambia el JWT por la clave interna hacia adentro | `gateway/auth.go:117` (`resolver`) |
| Límite de tráfico: token bucket por identidad | `gateway/limite.go:41` (`nuevoLimitador`), `:92` (`limitar`) |
| `429` con `Retry-After` en segundos enteros | `gateway/limite.go:122` |
| Login con contraseña de relleno para no filtrar si el usuario existe | `gateway/auth.go:166` (`login`) |
| Reintento en otra réplica solo si falló la conexión sin escribir | `gateway/proxy.go` (`reenviar` / `intentar`) |
| El ABM y el stock entran por prefijo, sin enumerar rutas | `gateway/stock.go:23` y `:28` |

---

## 9. Caché (Redis) y búsqueda (Meilisearch)

| Qué afirmo | Dónde |
|---|---|
| La caché es un decorador, no una rama en el dominio | `redis/cache.go:70` |
| Clave versionada | `redis/cache.go:24` (`ofertas:v1:`) |
| TTL de 60 s como red de seguridad | `redis/cache.go:26` |
| Timeout de 50 ms y **falla abierta** | `redis/cache.go:31` |
| Centinela para un SKU que no existe (evita golpear la base) | `redis/cache.go:33` (`no-existe`) |
| `singleflight` contra la estampida | `redis/cache.go:16` y `:56` |
| La invalidación la dispara el consumidor y **no** puede frenar el evento | `consumidor.go` (`invalidar`, solo loguea si falla) |
| Los agregados del documento salen de SQL, no de la aplicación | `postgres/indexacion.go` (`sqlDocumentos`) |
| Reconstrucción con índice temporal e intercambio: la búsqueda no queda vacía | `meilisearch/cliente.go:288` (`Reconstruir`) |

---

## 10. Resiliencia

| Qué afirmo | Dónde |
|---|---|
| Circuit breaker, solo hacia FAV | `import-service/internal/resiliencia/breaker.go:42` y `:68` |
| La última importación válida vale 24 h; después se retiran las ofertas | `sincronizacion/sincronizador.go:247` (`retirarSiVencio`) |
| Reintentos con jitter hacia proveedores | `stock-service/internal/proveedores/cliente.go` (`conJitter`) |
| Misma `Idempotency-Key` al reintentar hacia FAV | `stock-service/internal/fav/cliente.go` (`CrearPedido`) |
| Verificación HMAC del webhook | `stock-service/internal/fav/aviso.go` (`VerificarFirma`) |
| Apagado ordenado | cada `cmd/server/main.go` (`srv.Shutdown`) |

---

## Cómo contestar "mostrame dónde"

1. Nombrar el archivo **y por qué está ahí** ("en el adaptador, porque el dominio
   no puede conocer HTTP").
2. Abrirlo y leer el comentario de arriba de la función: casi todas dicen el *por
   qué*, que es lo que se está evaluando.
3. Si la pregunta es "¿y cómo sabés que funciona?", el test está al lado: mismo
   paquete, `_test.go`. Para lo que necesita infraestructura, el
   `_integration_test.go` con testcontainers.

# Demo y checklist del final individual (4/12)

En la presentación grupal del 13/11 el TP sacó **7** y el profesor marcó tres
faltantes. Este documento es qué se agregó, cómo mostrarlo en vivo y qué decir
mientras corre. El repaso teórico va aparte, en
[`FINAL-TEORIA.md`](FINAL-TEORIA.md).

Todo el recorrido está automatizado en
[`scripts/demo-final.sh`](../scripts/demo-final.sh): usa **un solo
`X-Request-ID`** para todas las llamadas, que es lo que después permite mostrar
la trazabilidad sin buscar nada a mano.

Para mostrar **una pieza sola** en vez del flujo completo —la caché, la DLQ, el
límite de tráfico, el failover, el breaker— está
[`scripts/disparar.sh`](../scripts/disparar.sh):

```bash
bash scripts/disparar.sh            # lista los 17 elementos
bash scripts/disparar.sh cache dlq  # los que haga falta, en ese orden
bash scripts/disparar.sh todo       # todos, dejando para el final los que apagan contenedores
```

## 1. Los tres faltantes y dónde quedaron

| Lo que marcó el profesor | Qué se hizo | Dónde |
|---|---|---|
| **ABM de proveedores y productos**, con cada cambio viajando por RabbitMQ y viéndose en el ranking, en Redis y en Meilisearch; "en Mongo" | API nueva en `import-service`: escribe el catálogo en MongoDB y publica `ListaPreciosActualizada` con `motivo: "abm"`. `proveedores-service` lo aplica en PostgreSQL, invalida Redis y reindexa. | [ADR-015](adr/ADR-015-abm-catalogo.md), [`internal/catalogo`](../services/import-service/internal/catalogo/catalogo.go) |
| **ABM de stock** | `POST`/`PUT`/`DELETE` en `/api/v1/stock/productos`, respetando las capas y el bloqueo de fila de la reserva. | [ADR-016](adr/ADR-016-abm-stock.md), `services/stock-service/internal/{handler,service,repository}` |
| **Trazabilidad con un mismo id entre microservicios** | El `X-Request-ID` se centralizó en `pkg/observabilidad`, viaja en el header de toda llamada saliente y en el campo `request_id` del sobre del evento. El consumidor lo lee: antes el id llegaba al sobre y moría ahí. | [ADR-011](adr/ADR-011-observabilidad.md), [`correlacion.go`](../pkg/observabilidad/correlacion.go) |

Los saltos que el profesor pidió revisar:

| Salto | Antes | Ahora |
|---|---|---|
| `api-gateway → proveedores-service` | ya propagaba | sin cambios |
| `stock-service → proveedores-service` | no propagaba | `TransporteConRequestID` en el cliente |
| `stock-service → FAV` | no propagaba | ídem |
| `proveedores-service → Meilisearch` | no propagaba | ídem |
| el consumidor del evento | el `request_id` llegaba en el sobre y no se usaba | lo pone en el contexto antes de abrir el span |
| `import-service` (API interna) | no tenía middleware de `X-Request-ID` | lo tiene |
| ciclos de fondo | ya tenían id propio | además loguean con contexto |

## 2. Preparar la máquina

```bash
cp .env.example .env          # si no está
docker compose up -d --build  # 14 contenedores
docker compose ps             # esperar a que estén healthy
```

Si venís de un volumen viejo: `docker compose down -v` primero (la base `stock`
y las colas con argumentos nuevos solo se crean con el volumen vacío).

Abrir en pestañas, antes de empezar:

- **Jaeger** <http://localhost:16686>
- **RabbitMQ** el puerto de `PUERTO_RABBITMQ_UI` en tu `.env` (usuario y clave de `.env` también). Suele ser <http://localhost:15672>, pero si en la máquina corre otro proyecto que lo tenga tomado hay que moverlo: hoy está en <http://localhost:15673>
- **Grafana** <http://localhost:3000>
- el frontend <http://localhost:8080>

## 3. Guion de 6 minutos

Correr `bash scripts/demo-final.sh` y narrar. Los tiempos son de referencia.

### Bloque 1 — El punto de partida (0:30)

> "Antes del ABM el catálogo solo se podía cambiar de dos formas: editando el
> seed SQL y reconstruyendo la base, o esperando la importación de FAV. Este es
> el ranking de un panel; fijate quién está primero."

El paso 0 del script muestra `GET /api/v1/proveedores/recomendados`.

### Bloque 2 — El alta viaja por la cola (1:30)

> "Doy de alta un proveedor con una oferta de un peso, para que gane el ranking.
> La respuesta es un **202**, no un 200: el cambio ya está guardado en MongoDB y
> el evento publicado, pero verlo en el ranking depende de que el consumidor lo
> aplique. Me devuelve el `evento_id` y la `secuencia` para poder seguirlo."

Pasos 1 a 1.3. Lo que hay que señalar:

- el **ranking** cambió: el proveedor nuevo quedó primero;
- la **búsqueda** (Meilisearch) ya lo lista en `proveedores` y bajó `precio_min`;
- la **clave de Redis** se borró al aplicar el evento.

> "Son las tres vistas que el profe pidió ver. Y ninguna la escribió el ABM: las
> tres cuelgan del consumidor del evento, que es el mismo que usa la importación
> de FAV. El ABM no abre ninguna conexión a la base de `proveedores-service`."

### Bloque 3 — Modificación y baja (1:00)

Pasos 1.4 a 1.6.

> "La modificación es el mismo `PUT` sobre la misma URL: es idempotente. Y acá
> una decisión que vale la pena contar: cuando doy de baja un producto, quién
> decide si el producto desaparece **no es el ABM, es el consumidor**, porque
> 'no le queda ninguna oferta' depende de todos los proveedores y el único que
> los ve a todos es `proveedores-service`. Si otro lo sigue ofreciendo, el
> producto queda; si no, se borra y además se borra su documento del índice."

Si preguntan por el bug: el indexador solo sabía escribir. Un producto borrado
de PostgreSQL dejaba su documento viejo en Meilisearch para siempre, porque
`Indexar` solo escribe lo que existe y `QuitarPendientes` sacaba el SKU de la
cola. Lo destapó la baja.

### Bloque 4 — Lo que el ABM no deja hacer (0:30)

Pasos 1.7 y 1.8.

> "El catálogo de FAV no se edita a mano: **409 PROVEEDOR_GESTIONADO**. Si lo
> dejara, la sincronización de cinco minutos revertiría el cambio. Así cada
> proveedor tiene un solo escritor y las secuencias no se pisan."

### Bloque 5 — ABM de stock (1:00)

Paso 2.

> "Alta, modificación y baja de stock. Tres cosas que vale aclarar sin que las
> pregunten: `reservado` no es editable, porque son unidades comprometidas con
> una reserva y solo las mueve la reserva; la modificación va dentro de una
> transacción que primero bloquea la fila con `FOR UPDATE`, igual que la reserva,
> porque escribe un disponible absoluto; y la baja se rechaza si hay unidades
> reservadas o si la foreign key encuentra historial."

> "Y este ABM **no publica evento**, a diferencia del de catálogo. No es
> inconsistencia: el stock es privado de `stock-service`, nadie más lo cachea ni
> lo indexa, así que un evento no tendría consumidor. Es el mismo criterio por el
> que retiramos `StockBajoMinimo`."

### Bloque 6 — Trazabilidad (1:00)

Pasos 3 y 4.

> "Todas las llamadas de esta demo llevaron el mismo `X-Request-ID`. Acá está el
> conteo de líneas por servicio: gateway, import-service, las dos réplicas de
> proveedores-service y stock-service. El mismo valor cruzó HTTP y cruzó la cola:
> por HTTP va en el header, por RabbitMQ va en un campo del sobre del evento."

> "Y de cualquiera de esas líneas saco el `trace_id` y lo pego en Jaeger: eso es
> la traza. Son dos identificadores con públicos distintos, y está en el ADR-011:
> el `X-Request-ID` es para quien nos consume y no cambia en ningún salto; el
> `trace_id` es para nosotros."

### Bloque 7 — La cola y la DLQ (0:30)

Paso 5, y en la UI de RabbitMQ mostrar las dos colas.

> "La cola principal y la de fallidos. Un dato: la principal tiene
> `x-single-active-consumer`, así que rechaza `basic.get` y el botón *Get
> messages* de la UI falla ahí; en la DLQ funciona."

## 4. Lo que hay que decir sin que lo pregunten

1. **Por qué el ABM está en `import-service` y no en `proveedores-service`.** Si
   lo pusiera donde está la base, la cola sería decoración: el mismo servicio
   escribiría y reaccionaría. Con el ABM del otro lado, el que escribe y el que
   aplica son servicios distintos con bases distintas y la cola es el único
   camino. Y era lo que pidió el profe: "en Mongo".
2. **El nombre del servicio quedó corto.** `import-service` ya no solo importa:
   es el dueño del catálogo. Está anotado en el ADR-015 como deuda; no se renombró
   a cuatro días del final porque tocaba el compose, los Dockerfile, las
   variables y el CI.
3. **El `202` y la consistencia eventual.** Entre el `202` y el ranking pasa el
   tiempo del consumidor; hasta el índice, hasta 2 s más. Un cliente que escribe
   y lee de inmediato puede leer lo viejo, y es el mismo retraso que ya tenía la
   importación.
4. **El ABM valida el nombre y el CUIT antes de publicar** porque en PostgreSQL
   son `UNIQUE`: si no, el evento se publicaría, la transacción del consumidor
   fallaría y el cambio terminaría en la DLQ después de que el cliente ya recibió
   su `202`.
5. **Una violación de restricción va directo a la DLQ,** sin gastar las tres
   entregas: no mejora con el tiempo y, mientras se reintenta, la cola no avanza
   (prefetch 1).

## 5. Preguntas probables

**¿Cómo pruebo que el evento pasó de verdad por RabbitMQ y no es una llamada
directa?** Tres formas: apagar el broker (`docker compose stop rabbitmq`), hacer
un alta y ver que responde `202` con `publicado: false` y que el cambio **no**
aparece en el ranking; levantarlo y ver que a los 15 s aparece solo, por el ciclo
de outbox. En la UI de RabbitMQ se ve el contador de la cola. Y en Jaeger el span
del consumidor cuelga del span del que publicó, por el `traceparent` del sobre.

**¿Qué pasa si el mismo evento llega dos veces?** Se descarta por `evento_id`,
que se inserta en `eventos_procesados` en la misma transacción que el cambio. Y
si llega uno atrasado, se descarta por `secuencia`: el `WHERE` del `ON CONFLICT
DO UPDATE` no afecta ninguna fila si la secuencia no avanza.

**¿Por qué un ABM publica evento y el otro no?** Porque la pregunta correcta no
es "¿es una escritura?" sino "¿hay una vista derivada en otro servicio?".
Catálogo: tres (ranking, caché, índice), en otro servicio. Stock: ninguna.

**¿Y si dos personas usan el ABM al mismo tiempo?** El índice único
`(proveedor.codigo, proveedor.secuencia)` de MongoDB impide que dos cambios del
mismo proveedor tomen la misma secuencia: el segundo falla y hay que repetirlo.
En el ABM de stock, gana el último; está asumido en el ADR-016.

**¿Puedo modificar un proveedor del seed?** Sí, declarándolo en el alta con su
`id` explícito: desde ahí el ABM también gobierna su catálogo. El ABM no conoce
el seed por su cuenta, porque no lee la base del otro servicio.

**¿Qué pasa si Meilisearch está caído cuando doy de baja?** El SKU queda en
`skus_por_reindexar` —se escribe en la misma transacción que el cambio— y el
indexador lo reintenta cada 2 s hasta que el motor vuelva. El ranking, que sale
de PostgreSQL, ya está correcto.

## 6. Checklist antes de presentar

- [ ] `docker compose up -d --build` y los 14 contenedores en `healthy`
- [ ] `bash scripts/demo-final.sh` corre entero una vez de prueba
- [ ] Jaeger, RabbitMQ y Grafana abiertos en pestañas
- [ ] Tests verdes: `go vet ./... && go test -race -count=1 ./...` en los 6 módulos
- [ ] [`FINAL-TEORIA.md`](FINAL-TEORIA.md) leído, con los ADR a mano

#!/usr/bin/env bash
# Dispara cada elemento del sistema por separado, para poder mostrarlo en vivo
# sin acordarse de los comandos. Complementa a demo-final.sh, que recorre el
# flujo del ABM de punta a punta: este va pieza por pieza.
#
# Uso, desde la raíz del repo y con el sistema levantado:
#
#   bash scripts/disparar.sh              # lista los elementos
#   bash scripts/disparar.sh ranking      # uno
#   bash scripts/disparar.sh cache cola   # varios, en ese orden
#
# Variables: CLAVE (X-API-Key), BASE (gateway), SKU.
set -uo pipefail

CLAVE="${CLAVE:-}"
BASE="${BASE:-}"
SKU="${SKU:-PAN-450W-MONO}"
SKU_FAV="${SKU_FAV:-FAV-var-jean-mom-celeste-38}"
REQ="${REQ:-disparar-$(date +%H%M%S)}"

desde_env() { [[ -f .env ]] && grep -E "^$1=" .env | head -1 | cut -d= -f2-; }
[[ -z "$CLAVE" ]] && CLAVE="$(desde_env API_KEYS | cut -d, -f1)"
if [[ -z "$CLAVE" ]]; then
  echo "Falta la API key: exportá CLAVE=... o dejá API_KEYS en .env" >&2
  exit 1
fi
if [[ -z "$BASE" ]]; then
  BASE="http://localhost:$(desde_env PUERTO_GATEWAY)"
  [[ "$BASE" == "http://localhost:" ]] && BASE="http://localhost:8080"
fi
MOCK="${MOCK:-http://localhost:$(desde_env PUERTO_FAV_MOCK)}"
[[ "$MOCK" == "http://localhost:" ]] && MOCK="http://localhost:8090"
# El puerto de la UI de RabbitMQ sale del .env: si en la máquina hay otro
# proyecto con el 15672 tomado, acá está el que vale.
UI_RABBIT="http://localhost:$(desde_env PUERTO_RABBITMQ_UI)"
[[ "$UI_RABBIT" == "http://localhost:" ]] && UI_RABBIT="http://localhost:15672"

titulo() { printf '\n\033[1m=== %s\033[0m\n' "$*"; }
nota() { printf '    %s\n' "$*"; }
mirar() { printf '\n\033[1;33m→ qué mirar:\033[0m %s\n' "$*"; }

api() {
  local metodo="$1" ruta="$2" cuerpo="${3:-}"
  local args=(-sS -X "$metodo" -H "X-API-Key: $CLAVE" -H "X-Request-ID: $REQ" -w '\n[status %{http_code}]\n')
  [[ -n "$cuerpo" ]] && args+=(-H 'Content-Type: application/json' -d "$cuerpo")
  curl "${args[@]}" "$BASE$ruta"
}

redis() { docker compose exec -T redis sh -c "redis-cli -a \"\$REDIS_PASSWORD\" --no-auth-warning $*"; }

# interno llama a un servicio que no publica puerto al host. Las imágenes de
# nuestros servicios son mínimas y no traen wget ni curl, así que la llamada
# sale desde el contenedor de Redis, que es Alpine y está en la misma red.
interno() {
  local metodo="$1" url="$2"
  if [[ "$metodo" == "POST" ]]; then
    docker compose exec -T redis wget -qO- --post-data='' "$url" 2>/dev/null
  else
    docker compose exec -T redis wget -qO- "$url" 2>/dev/null
  fi
}
# Cada base con su usuario, como la usa su servicio (ADR-003).
psql_prov() {
  docker compose exec -T postgres psql -U "$(desde_env POSTGRES_USER)" \
    -d "$(desde_env POSTGRES_DB)" -c "$1"
}
psql_stock() {
  docker compose exec -T -e PGPASSWORD="$(desde_env STOCK_DB_PASSWORD)" postgres \
    psql -U "$(desde_env STOCK_DB_USER)" -d "$(desde_env STOCK_DB)" -c "$1"
}

# --- elementos ----------------------------------------------------------------

el_estado() {
  titulo "Estado del sistema"
  docker compose ps --format 'table {{.Service}}\t{{.Status}}'
  nota "Grafana no declara healthcheck: son 13 healthy de 14 contenedores."
  titulo "Salud del gateway"
  curl -sS "$BASE/readyz" -w '\n[status %{http_code}]\n'
  titulo "Estado de la importación"
  interno GET http://import-service:8080/estado ||
    nota "(si falla: docker compose logs import-service)"
}

el_ranking() {
  titulo "Ranking: la capacidad publicada (PostgreSQL + dominio)"
  nota "Ordena por costo total = precio × cantidad × (1 − descuento) + flete,"
  nota "y descarta a quien no tiene stock suficiente."
  api GET "/api/v1/proveedores/recomendados?producto=$SKU&cantidad=10&limite=5"
  mirar "el orden por costo_total, no por precio_unitario"
}

el_busqueda() {
  titulo "Búsqueda indexada (Meilisearch): filtros, orden y paginación"
  api GET "/api/v1/productos/buscar?q=panel&tamanio=3&pagina=1"
  nota "Con filtro y orden:"
  api GET "/api/v1/productos/buscar?categoria=paneles&con_stock=true&orden=precio_asc&tamanio=3"
  mirar "total, pagina y tamanio; y que precio_min viene de las ofertas con stock"
}

el_cache() {
  titulo "Caché (Redis): decorador, TTL y falla abierta"
  nota "1) La clave y su TTL bajando:"
  redis "DEL ofertas:v1:$SKU" >/dev/null
  api GET "/api/v1/proveedores/recomendados?producto=$SKU&cantidad=1&limite=1" >/dev/null
  redis "TTL ofertas:v1:$SKU"
  sleep 2
  redis "TTL ofertas:v1:$SKU"
  nota "2) Aciertos y fallos acumulados:"
  redis "INFO stats" | grep -E "keyspace_hits|keyspace_misses"
  nota "3) Latencia con caché:"
  curl -sS -o /dev/null -H "X-API-Key: $CLAVE" -w '    con cache:  %{time_total}s\n' \
    "$BASE/api/v1/proveedores/recomendados?producto=$SKU&cantidad=1&limite=1"
  mirar "el TTL baja de 60 hacia 0; los hits suben; y si parás Redis sigue en 200, más lento"
  nota "Para la falla abierta: docker compose stop redis && (repetir) && docker compose start redis"
}

el_cola() {
  titulo "La cola: un cambio en FAV viaja por RabbitMQ"
  nota "1) Estado de las colas antes:"
  docker compose exec -T rabbitmq rabbitmqctl list_queues name messages 2>/dev/null | grep -E 'lista-precios|name'
  # El precio cambia en cada corrida: repetir el mismo valor hace que la
  # importación responda "sin_cambios" y no publique nada. Es lo correcto, pero
  # no demuestra nada.
  local precio=$((30000 + RANDOM % 9000))
  nota "2) Cambio de precio en el mock de FAV, a $precio:"
  curl -sS -X POST "$MOCK/_mock/precio" -H 'Content-Type: application/json' \
    -d "{\"varianteId\":\"${SKU_FAV#FAV-}\",\"precio\":$precio}" -w '\n[status %{http_code}]\n'
  nota "3) Forzar la sincronización (sin esperar los 5 minutos):"
  interno POST http://import-service:8080/sincronizar || nota "(no respondió)"
  echo
  sleep 4
  nota "4) Publicación y consumo, con el MISMO evento_id:"
  docker compose logs import-service --since 2m 2>/dev/null | grep -E "evento publicado|sincronización" | tail -3
  docker compose logs proveedores-service-1 proveedores-service-2 --since 2m 2>/dev/null | grep "evento aplicado" | tail -3
  nota "5) El efecto en el ranking:"
  api GET "/api/v1/proveedores/recomendados?producto=$SKU_FAV&cantidad=1&limite=3"
  mirar "el evento_id repetido en las dos líneas, y el precio nuevo en el ranking"
}

# pendientes_catalogo cuenta los eventos del ABM sin publicar. El /estado de
# import-service informa el outbox de la importación, que es otra colección.
pendientes_catalogo() {
  docker compose exec -T mongodb mongosh --quiet \
    -u "$(desde_env MONGO_USER)" -p "$(desde_env MONGO_PASSWORD)" --authenticationDatabase admin \
    "${MONGO_DB:-importaciones}" --eval \
    'print("    catalogo_cambios sin publicar: " + db.catalogo_cambios.countDocuments({"evento.publicado":false}))' \
    2>/dev/null || nota "(no se pudo consultar MongoDB)"
}

el_outbox() {
  titulo "Outbox: el broker caído no pierde el cambio"
  nota "1) Se apaga RabbitMQ:"
  docker compose stop rabbitmq
  nota "2) Un alta del ABM igual queda hecha, con publicado:false:"
  local alta
  alta="$(api POST /api/v1/catalogo/proveedores \
    '{"codigo":"outbox-demo","nombre":"Outbox Demo SRL","cuit":"30-10101010-1","productos":[{"sku":"DEMO-OUTBOX","nombre":"Producto de prueba","categoria":"paneles","precio_unitario":10,"stock_disponible":5}]}')"
  echo "$alta"
  local evento
  evento="$(printf '%s' "$alta" | grep -o '"evento_id":"[^"]*"' | head -1 | cut -d'"' -f4)"
  mirar '"publicado": false, y 202 igual: el cambio está guardado en MongoDB'
  nota "El evento quedó pendiente en la colección del ABM:"
  pendientes_catalogo
  nota "Y el ranking todavía NO lo tiene (nadie aplicó nada):"
  api GET "/api/v1/proveedores/recomendados?producto=DEMO-OUTBOX&cantidad=1&limite=3"

  nota "3) Vuelve el broker; el ciclo de outbox publica en hasta 15 s:"
  docker compose start rabbitmq
  sleep 30
  nota "El evento $evento salió y el consumidor lo aplicó:"
  docker compose logs import-service proveedores-service-1 proveedores-service-2 --since 2m 2>/dev/null |
    grep "$evento" | tail -3
  nota "Pendientes del ABM ahora:"
  pendientes_catalogo
  nota "Y el ranking ya lo tiene, sin que nadie repitiera la operación:"
  api GET "/api/v1/proveedores/recomendados?producto=DEMO-OUTBOX&cantidad=1&limite=3"
  nota "Limpieza: se da de baja el proveedor de la prueba."
  api DELETE "/api/v1/catalogo/proveedores/outbox-demo" >/dev/null
  mirar "el mismo request_id en las dos líneas, y el cambio aplicado solo al volver el broker"
}

el_dlq() {
  titulo "Cola de fallidos (DLQ): lo que no se arregla reintentando"
  nota "Se da de alta un proveedor con el nombre de FAV, que en PostgreSQL es UNIQUE."
  nota "El ABM no lo puede detectar —FAV no está en su MongoDB, está en el seed—, así"
  nota "que el evento se publica y el consumidor lo rechaza con 23505."
  local codigo="dlq-demo"
  # Si quedó de una corrida anterior, se da de baja: mientras exista, la
  # validación propia del ABM rechaza el alta con 409 PROVEEDOR_EN_USO y no se
  # llega a publicar nada. Y se vacía la DLQ para arrancar en cero.
  api DELETE "/api/v1/catalogo/proveedores/$codigo" >/dev/null 2>&1
  sleep 2
  docker compose exec -T rabbitmq rabbitmqctl purge_queue \
    proveedores-service.lista-precios.dlq >/dev/null 2>&1

  local alta
  alta="$(api POST /api/v1/catalogo/proveedores \
    "{\"id\":990,\"codigo\":\"$codigo\",\"nombre\":\"FAV (tienda de ropa)\",\"cuit\":\"30-90909090-9\"}")"
  echo "$alta"
  local evento
  evento="$(printf '%s' "$alta" | grep -o '"evento_id":"[^"]*"' | head -1 | cut -d'"' -f4)"
  sleep 3
  nota "El consumidor manda ESE evento ($evento) a la DLQ sin reintentar:"
  docker compose logs proveedores-service-1 proveedores-service-2 --since 2m 2>/dev/null |
    grep "$evento" | tail -2
  nota "Y queda en la cola de fallidos:"
  docker compose exec -T rabbitmq rabbitmqctl list_queues name messages 2>/dev/null | grep -E 'dlq|name'
  mirar "un solo intento, no tres: el mensaje no mejora con el tiempo"
  nota "En la UI ($UI_RABBIT) la DLQ sí deja usar 'Get messages'; la cola"
  nota "principal no, por x-single-active-consumer. Ahí se ve el sobre entero,"
  nota "con su request_id, así que se puede rastrear de dónde salió."
  nota ""
  nota "Esto es la consecuencia que el ADR-015 declara: el ABM registró el cambio"
  nota "en MongoDB y PostgreSQL no lo aplicó, así que las dos vistas difieren"
  nota "hasta que alguien mire la DLQ. Por eso el ABM valida de antemano todo lo"
  nota "que puede: un 409 en la cara del cliente es mejor que un 202 seguido de"
  nota "un evento muerto. Lo que no puede validar es justo esto, porque FAV vive"
  nota "en el seed de la otra base y el ABM no la lee."
  nota ""
  nota "Limpieza: se vacía la cola de fallidos (el documento de '$codigo' queda en"
  nota "MongoDB a propósito: es el historial del ABM)."
  docker compose exec -T rabbitmq rabbitmqctl purge_queue \
    proveedores-service.lista-precios.dlq 2>&1 | tail -1
}

el_abm() {
  titulo "ABM de catálogo: el recorrido completo"
  nota "Para el recorrido narrado conviene: bash scripts/demo-final.sh"
  api GET "/api/v1/catalogo/proveedores"
  mirar "el estado que el ABM tiene en MongoDB, con su secuencia por proveedor"
}

el_stock() {
  titulo "ABM de stock"
  api POST /api/v1/stock/productos '{"sku":"DEMO-DISPARAR","disponible":10,"minimo":2}'
  api PUT /api/v1/stock/productos/DEMO-DISPARAR '{"disponible":25,"minimo":5}'
  api GET /api/v1/stock/DEMO-DISPARAR
  api DELETE /api/v1/stock/productos/DEMO-DISPARAR
  mirar "201 → 200 → 200 → 204, y que reservado nunca se toca"
}

el_reserva() {
  titulo "Reserva sin sobreventa (RN-13)"
  api POST /api/v1/stock/productos '{"sku":"DEMO-RESERVA","disponible":5,"minimo":0}' >/dev/null
  nota "1) Una reserva normal:"
  curl -sS -X POST -H "X-API-Key: $CLAVE" -H "Idempotency-Key: $REQ-1" \
    -H 'Content-Type: application/json' -d '{"sku":"DEMO-RESERVA","cantidad":3}' \
    -w '\n[status %{http_code}]\n' "$BASE/api/v1/stock/reservas"
  nota "2) El MISMO Idempotency-Key: 200 y no crea nada nuevo:"
  curl -sS -X POST -H "X-API-Key: $CLAVE" -H "Idempotency-Key: $REQ-1" \
    -H 'Content-Type: application/json' -d '{"sku":"DEMO-RESERVA","cantidad":3}' \
    -w '\n[status %{http_code}]\n' "$BASE/api/v1/stock/reservas"
  nota "3) Pedir más de lo que queda: 409 STOCK_INSUFICIENTE:"
  curl -sS -X POST -H "X-API-Key: $CLAVE" -H "Idempotency-Key: $REQ-2" \
    -H 'Content-Type: application/json' -d '{"sku":"DEMO-RESERVA","cantidad":99}' \
    -w '\n[status %{http_code}]\n' "$BASE/api/v1/stock/reservas"
  nota "4) La fila, con disponible y reservado:"
  psql_stock "SELECT sku, disponible, reservado FROM stock_productos WHERE sku='DEMO-RESERVA';"
  nota "5) La baja se rechaza: hay unidades reservadas."
  api DELETE /api/v1/stock/productos/DEMO-RESERVA
  mirar "el 201 y el 200 con el mismo id de reserva; disponible 2 / reservado 3; y el 409"
}

el_limite() {
  titulo "Límite de tráfico: 429 con Retry-After"
  # Las 300 van en UNA sola invocación de curl con -Z (transferencias
  # paralelas). Con un proceso por request, el costo de arrancar curl deja el
  # ritmo en unas 25 por segundo: por debajo del límite de 50, así que no se
  # vería ningún 429.
  nota "300 requests con la misma clave, 60 en paralelo (ráfaga de 100, 50 por segundo):"
  local url="$BASE/api/v1/proveedores/recomendados?producto=$SKU&cantidad=1&limite=1"
  local args=()
  local i
  for ((i = 0; i < 300; i++)); do
    # Un -o por URL: con varias URLs, curl los aplica en orden.
    args+=(-o /dev/null "$url")
  done
  curl -sS -Z --parallel-max 60 -H "X-API-Key: $CLAVE" -w '%{http_code}\n' "${args[@]}" |
    sort | uniq -c | sed 's/^/    /'
  # El cuerpo hay que capturarlo DENTRO de una ráfaga: el balde se repone a 50
  # por segundo, así que una request suelta después ya encuentra fichas y
  # devuelve 200.
  nota "La respuesta completa de un 429, capturada dentro de la ráfaga:"
  local dir
  dir="$(mktemp -d)"
  args=()
  for ((i = 0; i < 20; i++)); do
    # -i mete los headers en el mismo archivo que el cuerpo, así cada
    # respuesta queda completa y sin mezclarse con las otras.
    args+=(-o "$dir/$i" "$url")
  done
  curl -sS -i -Z --parallel-max 20 -H "X-API-Key: $CLAVE" "${args[@]}" >/dev/null 2>&1
  local f
  for f in "$dir"/*; do
    if head -1 "$f" | grep -q 429; then
      grep -iE "^HTTP/|^retry-after|LIMITE_EXCEDIDO" "$f" | sed 's/^/    /'
      break
    fi
  done
  rm -rf "$dir"
  mirar "aparecen 429 además de los 200, y el header Retry-After en segundos"
}

el_failover() {
  titulo "Balanceo: una réplica caída no corta el servicio"
  nota "Se apaga proveedores-service-2:"
  docker compose stop proveedores-service-2
  sleep 6
  local ok=0 total=20
  for _ in $(seq 1 $total); do
    local c
    c="$(curl -sS -o /dev/null -H "X-API-Key: $CLAVE" -w '%{http_code}' \
      "$BASE/api/v1/proveedores/recomendados?producto=$SKU&cantidad=1&limite=1")"
    [[ "$c" == "200" ]] && ok=$((ok + 1))
  done
  nota "$ok de $total requests en 200 con una réplica caída."
  docker compose logs api-gateway --since 1m 2>/dev/null | grep -E "upstream caído|réplica" | tail -2
  nota "Se vuelve a levantar:"
  docker compose start proveedores-service-2
  mirar "20 de 20 en 200, y la línea del gateway marcando la réplica caída"
}

el_breaker() {
  titulo "Circuit breaker hacia FAV"
  nota "Se pone el mock en modo caído:"
  curl -sS -X POST "$MOCK/_mock/modo" -H 'Content-Type: application/json' \
    -d '{"modo":"caido"}' -w '\n[status %{http_code}]\n'
  nota "Tres sincronizaciones seguidas: a la cuarta el breaker ya no llama a FAV."
  for i in 1 2 3 4; do
    interno POST http://import-service:8080/sincronizar >/dev/null
    nota "  intento $i"
  done
  docker compose logs import-service --since 2m 2>/dev/null | grep -iE "breaker|abierto|fallida" | tail -4
  nota "Se restaura el mock:"
  curl -sS -X POST "$MOCK/_mock/modo" -H 'Content-Type: application/json' -d '{"modo":"normal"}' >/dev/null
  # El breaker queda abierto 3,5 intervalos (unos 17 min con 5 m) y su estado
  # vive en memoria, así que se reinicia el servicio: si no, la demo de la cola
  # no funcionaría durante todo ese rato porque la sincronización se saltea.
  nota "Y se reinicia import-service para cerrar el breaker, que si no queda"
  nota "abierto unos 17 minutos y la demo de la cola no andaría:"
  docker compose restart import-service 2>&1 | tail -1
  local i
  for i in $(seq 1 20); do
    [[ "$(docker compose ps import-service --format '{{.Status}}' | grep -c healthy)" == "1" ]] && break
    sleep 3
  done
  interno GET http://import-service:8080/estado | grep -o '"circuit_breaker":"[^"]*"' | sed 's/^/    /'
  mirar "las primeras tres fallan contra FAV; la cuarta falla sin llamarlo"
}

el_reindexar() {
  titulo "Reconstrucción del índice desde PostgreSQL"
  nota "El índice es derivado: siempre se puede rehacer."
  # MSYS_NO_PATHCONV=1 es para Git Bash en Windows: si no, convierte el
  # argumento /reindexar en una ruta de Windows y el exec falla.
  MSYS_NO_PATHCONV=1 docker compose exec -T proveedores-service-1 /reindexar 2>&1 | tail -5
  api GET "/api/v1/productos/buscar?q=panel&tamanio=2"
  mirar "la búsqueda nunca queda vacía: se carga un índice temporal y se intercambia"
}

el_persistencia() {
  titulo "Persistencia: una base por servicio (ADR-003)"
  nota "PostgreSQL de proveedores:"
  psql_prov "SELECT count(*) AS proveedores FROM proveedores; SELECT count(*) AS ofertas FROM ofertas;"
  nota "PostgreSQL de stock (otra base, otro usuario):"
  psql_stock "SELECT count(*) AS skus FROM stock_productos; SELECT count(*) AS reservas FROM reservas;"
  nota "MongoDB: las importaciones y los cambios del ABM:"
  docker compose exec -T mongodb mongosh --quiet \
    -u "$(desde_env MONGO_USER)" -p "$(desde_env MONGO_PASSWORD)" --authenticationDatabase admin \
    importaciones --eval 'printjson({importaciones: db.importaciones.countDocuments(), cambios_abm: db.catalogo_cambios.countDocuments()})' 2>/dev/null ||
    nota "(si falla, revisá MONGO_USER/MONGO_PASSWORD en .env)"
  nota "Las tablas de control del consumidor:"
  psql_prov "SELECT count(*) AS eventos_procesados FROM eventos_procesados; SELECT * FROM secuencias_proveedor ORDER BY proveedor_id;"
  nota "Y el aislamiento: el usuario de stock NO puede entrar a la base de proveedores."
  docker compose exec -T -e PGPASSWORD="$(desde_env STOCK_DB_PASSWORD)" postgres \
    psql -U "$(desde_env STOCK_DB_USER)" -d "$(desde_env POSTGRES_DB)" -c 'SELECT 1' 2>&1 |
    head -2
  mirar "dos bases distintas con un usuario cada una, el permiso denegado, y Mongo con otro modelo"
}

el_traza() {
  titulo "Seguir una request de punta a punta"
  local id="traza-$(date +%H%M%S)"
  nota "Una request con un id elegido a mano: $id"
  curl -sS -o /dev/null -H "X-API-Key: $CLAVE" -H "X-Request-ID: $id" \
    "$BASE/api/v1/proveedores/recomendados?producto=$SKU&cantidad=10&limite=3"
  sleep 1
  nota "Las líneas, una por servicio:"
  docker compose logs --since 2m 2>/dev/null | grep "$id"
  local trace
  trace="$(docker compose logs --since 2m 2>/dev/null | grep "$id" | grep -o '"trace_id":"[a-f0-9]*"' | head -1 | cut -d'"' -f4)"
  if [[ -n "$trace" ]]; then
    nota "La traza: http://localhost:16686/trace/$trace"
  fi
  mirar "el mismo request_id en las dos líneas, y el mismo trace_id para abrir Jaeger"
  nota "Para el recorrido que cruza la cola y los cuatro servicios: scripts/demo-final.sh"
}

el_metricas() {
  titulo "Métricas y alertas"
  nota "Las métricas del gateway (puerto interno 9091, no publicado):"
  interno GET http://api-gateway:9091/metrics |
    grep -E "^gateway_(http_requests_total|replicas_sanas|limite_rechazos_total)" | head -8 ||
    nota "(si falla, revisá PUERTO_METRICAS en el compose)"
  nota "Prometheus:  http://localhost:$(desde_env PUERTO_PROMETHEUS)/alerts"
  nota "Grafana:     http://localhost:$(desde_env PUERTO_GRAFANA) (tablero 'capacidad')"
  nota "RabbitMQ:    $UI_RABBIT"
  mirar "el histograma con el corte en 0,3 s, que es el umbral del objetivo de servicio"
}

# --- despachador --------------------------------------------------------------

declare -A ELEMENTOS=(
  [estado]=el_estado [ranking]=el_ranking [busqueda]=el_busqueda [cache]=el_cache
  [cola]=el_cola [outbox]=el_outbox [dlq]=el_dlq [abm]=el_abm [stock]=el_stock
  [reserva]=el_reserva [limite]=el_limite [failover]=el_failover [breaker]=el_breaker
  [reindexar]=el_reindexar [persistencia]=el_persistencia [traza]=el_traza
  [metricas]=el_metricas
)

# ORDEN es el de "todo": de lo inofensivo a lo que apaga contenedores.
ORDEN=(estado ranking busqueda cache persistencia traza abm stock reserva cola
  outbox dlq reindexar metricas limite failover breaker)

ayuda() {
  cat <<'AYUDA'
Disparar un elemento del sistema. Uso:

  bash scripts/disparar.sh <elemento> [<elemento>...]
  bash scripts/disparar.sh todo

Elementos (en el orden recomendado para una demo):

  estado        contenedores, salud del gateway y estado de la importación
  ranking       la capacidad publicada: costo total y descarte por stock
  busqueda      Meilisearch: filtros, orden y paginación
  cache         Redis: TTL bajando, aciertos, latencia
  persistencia  las dos bases de PostgreSQL y MongoDB, con sus conteos
  traza         una request seguida por los logs hasta Jaeger
  abm           el estado del catálogo que tiene el ABM
  stock         alta, modificación, consulta y baja de stock
  reserva       reserva sin sobreventa, idempotencia y 409
  cola          un cambio en FAV viajando por RabbitMQ hasta el ranking
  outbox        con el broker apagado el cambio no se pierde  (apaga rabbitmq)
  dlq           un evento que la base rechaza va directo a la DLQ
  reindexar     reconstrucción del índice desde PostgreSQL
  metricas      métricas del gateway, Prometheus y Grafana
  limite        429 con Retry-After                           (150 requests)
  failover      una réplica caída no corta el servicio        (apaga una réplica)
  breaker       el circuit breaker hacia FAV                  (tumba el mock)

Los tres últimos y `outbox` tocan el estado del sistema y lo restauran al
terminar. `todo` los corre al final por eso.
AYUDA
}

main() {
  if [[ $# -eq 0 ]]; then
    ayuda
    exit 0
  fi
  local pedidos=("$@")
  [[ "${pedidos[0]}" == "todo" ]] && pedidos=("${ORDEN[@]}")

  for e in "${pedidos[@]}"; do
    if [[ -z "${ELEMENTOS[$e]:-}" ]]; then
      echo "No conozco el elemento '$e'." >&2
      ayuda
      exit 1
    fi
  done
  for e in "${pedidos[@]}"; do
    "${ELEMENTOS[$e]}"
  done
  printf '\n'
  nota "Listo. Id de correlación de esta corrida: $REQ"
}

main "$@"

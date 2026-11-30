#!/usr/bin/env bash
# Recorre, de punta a punta y con un solo id de correlación, lo que el profesor
# marcó como faltante en la presentación del 13/11:
#
#   1. ABM de proveedores y productos, con cada cambio viajando por RabbitMQ y
#      viéndose en el ranking, en la caché (Redis) y en el índice (Meilisearch).
#   2. ABM de stock.
#   3. Trazabilidad: el mismo id en los logs de los cuatro servicios.
#
# Uso, desde la raíz del repo y con el sistema levantado
# (`docker compose up -d --build`):
#
#   bash scripts/demo-final.sh
#
# Variables: CLAVE (X-API-Key, por defecto la de .env), BASE (la del gateway),
# REQ (el id de correlación), SKU y PROVEEDOR.
set -euo pipefail

CLAVE="${CLAVE:-}"
BASE="${BASE:-}"
REQ="${REQ:-demo-final-$(date +%H%M%S)}"
SKU="${SKU:-PAN-450W-MONO}"
PROVEEDOR="${PROVEEDOR:-demo-solar}"
SKU_STOCK="${SKU_STOCK:-DEMO-ABM-STOCK}"

# La clave y el puerto salen de .env si no vinieron por variable: son los mismos
# que usa el compose.
desde_env() { [[ -f .env ]] && grep -E "^$1=" .env | head -1 | cut -d= -f2-; }
if [[ -z "$CLAVE" ]]; then
  CLAVE="$(desde_env API_KEYS | cut -d, -f1)"
fi
if [[ -z "$CLAVE" ]]; then
  echo "Falta la API key: exportá CLAVE=... o dejá API_KEYS en .env" >&2
  exit 1
fi
if [[ -z "$BASE" ]]; then
  BASE="http://localhost:$(desde_env PUERTO_GATEWAY)"
  [[ "$BASE" == "http://localhost:" ]] && BASE="http://localhost:8080"
fi

# --- utilidades ---------------------------------------------------------------

titulo() { printf '\n\033[1m=== %s\033[0m\n' "$*"; }
nota() { printf '    %s\n' "$*"; }

# pedir MÉTODO RUTA [CUERPO] — manda el id de correlación en todas las llamadas,
# que es lo que después permite encontrarlas juntas en los logs.
pedir() {
  local metodo="$1" ruta="$2" cuerpo="${3:-}"
  local args=(-sS -X "$metodo" -H "X-API-Key: $CLAVE" -H "X-Request-ID: $REQ" -w '\n[status %{http_code}]\n')
  if [[ -n "$cuerpo" ]]; then
    args+=(-H 'Content-Type: application/json' -d "$cuerpo")
  fi
  curl "${args[@]}" "$BASE$ruta"
}

# json extrae un campo simple sin depender de jq, que no está en todas las
# máquinas del grupo.
json() { grep -o "\"$1\":[^,}]*" | head -1 | cut -d: -f2- | tr -d '" '; }

# esperar_consumidor da tiempo a que el evento se aplique y se reindexe: el
# consumidor es inmediato, pero el indexador drena cada 2 s (ADR-006).
esperar_consumidor() { sleep "${ESPERA:-4}"; }

# clave_en_cache dice si las ofertas del SKU están en Redis. redis-server corre
# con --requirepass, así que redis-cli necesita la clave; la toma de la variable
# del propio contenedor para no pasarla por la línea de comandos.
clave_en_cache() {
  docker compose exec -T redis sh -c \
    "redis-cli -a \"\$REDIS_PASSWORD\" --no-auth-warning EXISTS 'ofertas:v1:$SKU'" |
    sed 's/^0$/    ofertas:v1:'"$SKU"' → 0  (no está)/; s/^1$/    ofertas:v1:'"$SKU"' → 1  (está en caché)/'
}

titulo "0 · Punto de partida"
nota "id de correlación: $REQ"
nota "ranking de $SKU antes de tocar nada:"
pedir GET "/api/v1/proveedores/recomendados?producto=$SKU&cantidad=10&limite=5"
nota "Esa consulta dejó las ofertas del SKU en la caché:"
clave_en_cache

# --- 1. ABM de proveedores y productos ----------------------------------------

titulo "1 · Alta de proveedor (POST /api/v1/catalogo/proveedores)"
nota "Escribe en MongoDB y publica ListaPreciosActualizada con motivo=abm."
ALTA="$(pedir POST /api/v1/catalogo/proveedores "$(cat <<JSON
{
  "codigo": "$PROVEEDOR",
  "nombre": "Demo Solar SRL",
  "cuit": "30-99999999-9",
  "productos": [
    {
      "sku": "$SKU",
      "nombre": "Panel 450W monocristalino",
      "categoria": "paneles",
      "precio_unitario": 1,
      "stock_disponible": 500
    }
  ]
}
JSON
)")"
echo "$ALTA"
EVENTO="$(printf '%s' "$ALTA" | json evento_id)"
nota "evento_id: ${EVENTO:-(ninguno)}"
esperar_consumidor

titulo "1.1 · La caché quedó invalidada (Redis)"
nota "Esto va ANTES de volver a leer el ranking: si se consultara primero, la"
nota "clave ya estaría repoblada y no se vería la invalidación. El TTL de 60 s"
nota "es solo la red de seguridad; lo que la saca es el evento (ADR-007)."
clave_en_cache

titulo "1.2 · El cambio se ve en el ranking"
nota "El precio de 1 peso hace que Demo Solar SRL quede primero."
pedir GET "/api/v1/proveedores/recomendados?producto=$SKU&cantidad=10&limite=5"
nota "Y esa consulta volvió a poblar la caché:"
clave_en_cache

titulo "1.3 · El cambio se ve en el índice (Meilisearch)"
nota "proveedores incluye a Demo Solar SRL y precio_min baja a 1."
pedir GET "/api/v1/productos/buscar?q=panel&tamanio=3"

titulo "1.4 · Modificación del producto (PUT .../productos/{sku})"
pedir PUT "/api/v1/catalogo/proveedores/$PROVEEDOR/productos/$SKU" "$(cat <<JSON
{
  "nombre": "Panel 450W monocristalino",
  "categoria": "paneles",
  "precio_unitario": 123456,
  "stock_disponible": 7
}
JSON
)"
esperar_consumidor
nota "Mismo proveedor, precio nuevo: ya no gana el ranking."
pedir GET "/api/v1/proveedores/recomendados?producto=$SKU&cantidad=10&limite=5"

titulo "1.5 · El estado guardado en MongoDB"
pedir GET "/api/v1/catalogo/proveedores/$PROVEEDOR"

titulo "1.6 · Baja del producto (DELETE .../productos/{sku})"
nota "Se borra la oferta. El producto no desaparece porque otros proveedores"
nota "del seed lo siguen ofreciendo: esa decisión la toma el consumidor."
pedir DELETE "/api/v1/catalogo/proveedores/$PROVEEDOR/productos/$SKU"
esperar_consumidor
pedir GET "/api/v1/proveedores/recomendados?producto=$SKU&cantidad=10&limite=5"

titulo "1.7 · El catálogo de FAV no se edita a mano"
nota "409 PROVEEDOR_GESTIONADO: lo gobierna la importación (ADR-015)."
pedir PUT "/api/v1/catalogo/proveedores/fav" '{"nombre":"FAV editado a mano"}'

titulo "1.8 · Baja del proveedor (DELETE /proveedores/{codigo})"
pedir DELETE "/api/v1/catalogo/proveedores/$PROVEEDOR"
esperar_consumidor
nota "Ya no está en el ABM:"
pedir GET "/api/v1/catalogo/proveedores/$PROVEEDOR"

# --- 2. ABM de stock ----------------------------------------------------------

titulo "2 · ABM de stock"
nota "Alta:"
pedir POST /api/v1/stock/productos "{\"sku\":\"$SKU_STOCK\",\"disponible\":10,\"minimo\":2}"
nota "Modificación (disponible y mínimo; 'reservado' no es editable):"
pedir PUT "/api/v1/stock/productos/$SKU_STOCK" '{"disponible":25,"minimo":5}'
nota "Consulta:"
pedir GET "/api/v1/stock/$SKU_STOCK"
nota "Una reserva deja unidades comprometidas:"
curl -sS -X POST -H "X-API-Key: $CLAVE" -H "X-Request-ID: $REQ" \
  -H 'Content-Type: application/json' -H "Idempotency-Key: $REQ-reserva" \
  -d "{\"sku\":\"$SKU_STOCK\",\"cantidad\":4}" \
  -w '\n[status %{http_code}]\n' "$BASE/api/v1/stock/reservas"
nota "Y entonces la baja se rechaza con 409 STOCK_EN_USO:"
pedir DELETE "/api/v1/stock/productos/$SKU_STOCK"
nota "Un alta repetida da 409 SKU_YA_EXISTE:"
pedir POST /api/v1/stock/productos "{\"sku\":\"$SKU_STOCK\",\"disponible\":1,\"minimo\":0}"

# --- 3. Trazabilidad ----------------------------------------------------------

titulo "3 · El mismo id en los cuatro servicios"
nota "Una línea por servicio, todas con request_id=$REQ:"
for servicio in api-gateway import-service proveedores-service-1 proveedores-service-2 stock-service; do
  n="$(docker compose logs --no-log-prefix "$servicio" 2>/dev/null | grep -c "$REQ" || true)"
  printf '    %-24s %s líneas\n' "$servicio" "$n"
done

nota "Ejemplos (gateway, import-service y el consumidor aplicando el evento):"
docker compose logs 2>/dev/null | grep "$REQ" | grep -E 'evento (aplicado|publicado)|cambio de catálogo|"msg":"request"' | head -8

if [[ -n "${EVENTO:-}" ]]; then
  nota "Las líneas del evento $EVENTO:"
  docker compose logs 2>/dev/null | grep "$EVENTO" | head -4
fi

TRACE="$(docker compose logs 2>/dev/null | grep "$REQ" | grep -o '"trace_id":"[a-f0-9]*"' | head -1 | cut -d'"' -f4 || true)"
titulo "4 · La traza en Jaeger"
if [[ -n "$TRACE" ]]; then
  nota "trace_id: $TRACE"
  nota "Abrir: http://localhost:16686/trace/$TRACE"
else
  nota "No se encontró un trace_id: ¿está levantado Jaeger (OTEL_EXPORTER_OTLP_ENDPOINT)?"
fi

titulo "5 · La cola"
nota "Mensajes en la cola principal y en la de fallidos:"
docker compose exec -T rabbitmq rabbitmqctl list_queues name messages 2>/dev/null |
  grep -E 'lista-precios' || nota "(no se pudo consultar RabbitMQ)"

titulo "Listo"
nota "id de correlación usado: $REQ"
nota "El proveedor $PROVEEDOR quedó dado de baja en el paso 1.8, así que el"
nota "sistema vuelve solo a su estado inicial salvo por $SKU_STOCK y su reserva,"
nota "que quedan a propósito: son la evidencia del 409 STOCK_EN_USO. Para"
nota "borrarlos hay que borrar primero la reserva, o levantar todo de nuevo con"
nota "docker compose down -v."

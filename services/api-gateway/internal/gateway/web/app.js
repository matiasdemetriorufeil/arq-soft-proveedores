// Frontend del TP: login → buscar producto → ranking de proveedores → reservar
// stock, y el ABM de catálogo y de stock. Solo le habla al api-gateway, con el
// JWT que devuelve el login.
"use strict";

const $ = (id) => document.getElementById(id);
const pesos = new Intl.NumberFormat("es-AR", { style: "currency", currency: "ARS" });

// nuevaClave genera la Idempotency-Key. crypto.randomUUID solo existe en
// contextos seguros (HTTPS o localhost): sobre http:// con una IP —como la VM de
// la nube— no está, así que hay un respaldo. Sin esto, reservar desde la nube
// fallaba en silencio.
const nuevaClave = () =>
  (crypto && crypto.randomUUID)
    ? crypto.randomUUID()
    : "web-" + Date.now().toString(16) + "-" + Math.random().toString(16).slice(2);

// El token vive en sessionStorage: se borra al cerrar la pestaña. Envuelto en
// try/catch porque en modo privado el acceso puede tirar.
const sesion = {
  leer() { try { return JSON.parse(sessionStorage.getItem("sesion")); } catch { return null; } },
  guardar(s) { try { sessionStorage.setItem("sesion", JSON.stringify(s)); } catch { /* sin storage */ } },
  borrar() { try { sessionStorage.removeItem("sesion"); } catch { /* sin storage */ } },
};

let actual = null;     // { token, usuario, vence }
let skuElegido = null;

// api llama al gateway. Los errores vienen como problem+json: se muestra su
// `detail`, y un 401 manda de vuelta al login (el token venció). Con
// `conEstado` devuelve { status, datos }, que es lo que necesita el ABM para
// poder mostrar el 202 y distinguirlo de un 200.
async function api(metodo, ruta, { cuerpo, headers = {}, conEstado = false } = {}) {
  const h = { ...headers };
  if (actual) h.Authorization = "Bearer " + actual.token;
  if (cuerpo !== undefined) h["Content-Type"] = "application/json";
  const res = await fetch(ruta, { method: metodo, headers: h, body: cuerpo === undefined ? undefined : JSON.stringify(cuerpo) });
  const rid = res.headers.get("X-Request-ID");
  if (rid) $("request-id").textContent = "request " + rid;
  const tipo = res.headers.get("Content-Type") || "";
  const datos = tipo.includes("json") ? await res.json() : null;
  if (!res.ok) {
    if (res.status === 401 && actual) { salir(); }
    let msg = (datos && datos.detail) || res.statusText;
    if (res.status === 429) msg += ` (esperá ${res.headers.get("Retry-After") || "unos"} s)`;
    const err = new Error(msg);
    err.status = res.status;
    err.code = datos && datos.code;
    throw err;
  }
  return conEstado ? { status: res.status, datos } : datos;
}

function mostrar(logueado) {
  $("vista-login").hidden = logueado;
  $("vista-app").hidden = !logueado;
  $("sesion").hidden = !logueado;
  if (logueado) $("usuario-actual").textContent = actual.usuario;
}

function salir() {
  actual = null;
  sesion.borrar();
  mostrar(false);
}

$("form-login").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const f = new FormData(ev.target);
  $("error-login").textContent = "";
  try {
    const r = await api("POST", "/api/v1/auth/login", { cuerpo: { usuario: f.get("usuario"), contrasena: f.get("contrasena") } });
    actual = { token: r.access_token, usuario: r.usuario, vence: Date.now() + r.expires_in * 1000 };
    sesion.guardar(actual);
    ev.target.reset();
    mostrar(true);
  } catch (e) {
    $("error-login").textContent = e.message;
  }
});

$("salir").addEventListener("click", salir);

// --- Pestañas Comprar / Administrar ---
document.querySelectorAll(".pestana").forEach((b) => {
  b.addEventListener("click", () => {
    document.querySelectorAll(".pestana").forEach((o) => o.classList.toggle("activa", o === b));
    $("vista-comprar").hidden = b.dataset.vista !== "comprar";
    $("vista-administrar").hidden = b.dataset.vista !== "administrar";
    if (b.dataset.vista === "administrar" && proveedoresABM === null) cargarProveedores();
  });
});

// --- Búsqueda (GET /api/v1/productos/buscar, Meilisearch) ---
// Busca mientras se escribe, con una pausa de 250 ms para no mandar una request
// por tecla. `vuelta` descarta respuestas viejas que lleguen tarde. Si la
// búsqueda no está disponible, el texto se usa como SKU exacto: el ranking no
// depende del índice (ADR-006).
let resultados = [];
let elegido = null;   // { sku, nombre }
let pausa = null;
let vuelta = 0;
// buscadorCaido distingue "el buscador no respondió" de "no hay resultados".
// Importa porque son dos mensajes distintos para el usuario, y porque con el
// buscador caído no se puede tratar el texto escrito como si fuera un código de
// producto: el ranking contestaría que ese producto no existe, que es otra cosa.
let buscadorCaido = false;

const NOTA_BUSQUEDA = $("nota-busqueda").textContent;

$("form-buscar").q.addEventListener("input", (ev) => {
  elegido = null;
  clearTimeout(pausa);
  const q = ev.target.value.trim();
  if (q.length < 2) { pintarResultados(null); return; }
  pausa = setTimeout(() => buscar(q), 250);
});

async function buscar(q) {
  const mia = ++vuelta;
  try {
    const r = await api("GET", `/api/v1/productos/buscar?q=${encodeURIComponent(q)}&tamanio=8`);
    if (mia !== vuelta) return;
    buscadorCaido = false;
    $("nota-busqueda").textContent = NOTA_BUSQUEDA;
    pintarResultados(r.resultados || []);
  } catch (e) {
    if (mia !== vuelta) return;
    buscadorCaido = true;
    pintarResultados(null);
    $("nota-busqueda").textContent = e.status === 503
      ? "El buscador no está disponible en este momento. Volvé a intentar en unos segundos, o escribí el código exacto del producto."
      : `No se pudo buscar: ${e.message}`;
  }
}

function pintarResultados(lista) {
  resultados = lista || [];
  const ul = $("resultados");
  ul.replaceChildren();
  if (lista === null) { ul.hidden = true; return; }
  if (lista.length === 0) {
    const li = document.createElement("li");
    li.className = "vacio";
    li.textContent = "Sin resultados. Probá con otra palabra o con el SKU exacto.";
    ul.appendChild(li);
  }
  lista.forEach((p) => {
    const li = document.createElement("li");
    const b = document.createElement("button");
    b.type = "button";
    if (elegido && elegido.sku === p.sku) b.className = "elegido";
    const nombre = document.createElement("span");
    nombre.className = "nombre";
    nombre.textContent = p.nombre || p.sku;
    const precio = document.createElement("span");
    precio.className = "precio";
    precio.textContent = p.precio_min == null ? "sin stock" : "desde " + pesos.format(p.precio_min);
    const detalle = document.createElement("span");
    detalle.className = "detalle";
    const prov = p.proveedores_con_stock === 1 ? "1 proveedor" : `${p.proveedores_con_stock} proveedores`;
    detalle.textContent = [p.sku, p.categoria, prov + " con stock"].filter(Boolean).join(" · ");
    b.append(nombre, precio, detalle);
    b.addEventListener("click", () => elegir(p));
    li.appendChild(b);
    ul.appendChild(li);
  });
  ul.hidden = false;
}

function elegir(p) {
  elegido = { sku: p.sku, nombre: p.nombre || p.sku };
  $("form-buscar").q.value = elegido.nombre;
  pintarResultados(resultados);
  $("form-buscar").requestSubmit();
}

// skuDelFormulario resuelve qué producto pidió el usuario: el resultado que
// eligió, si no el primero de la lista, y si no hay lista, el texto tal cual.
function skuDelFormulario(texto) {
  if (elegido) return elegido.sku;
  if (resultados.length > 0) { elegir(resultados[0]); return null; }
  return texto;
}

$("form-buscar").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const f = new FormData(ev.target);
  const texto = String(f.get("q")).trim();
  // Con el buscador caído, el texto escrito NO se manda como código de
  // producto: el ranking contestaría "no existe ese producto", que le echaría
  // la culpa al dato cuando el problema es nuestro. Solo se acepta si parece un
  // código (mayúsculas, dígitos y guiones), que es el camino de escape que la
  // nota ofrece.
  if (buscadorCaido && !elegido && !/^[A-Z0-9][A-Z0-9-]{2,}$/.test(texto)) {
    $("error-app").textContent = "El buscador no está disponible, así que no se puede buscar por nombre. Escribí el código exacto del producto (por ejemplo PAN-450W-MONO) o reintentá en unos segundos.";
    return;
  }
  const sku = skuDelFormulario(texto);
  if (!sku) return;   // elegir() ya volvió a mandar el formulario
  const cantidad = Number(f.get("cantidad"));
  $("error-app").textContent = "";
  $("resultado-reserva").textContent = "";
  skuElegido = sku;

  // El ranking y el stock son independientes: se piden a la vez, y si uno
  // falla el otro se muestra igual.
  const [ranking, stock] = await Promise.allSettled([
    api("GET", `/api/v1/proveedores/recomendados?producto=${encodeURIComponent(sku)}&cantidad=${cantidad}&limite=10`),
    api("GET", `/api/v1/stock/${encodeURIComponent(sku)}`),
  ]);

  const errores = [];
  if (ranking.status === "fulfilled") pintarRanking(ranking.value);
  else { $("bloque-ranking").hidden = true; errores.push(explicar("No se pudieron traer los proveedores", ranking.reason, sku)); }
  if (stock.status === "fulfilled") pintarStock(stock.value);
  else { $("bloque-stock").hidden = true; errores.push(explicar("No se pudo consultar el stock", stock.reason, sku)); }
  $("error-app").textContent = errores.join(" · ");
});

// explicar traduce el error a algo que le sirva a quien está mirando la
// pantalla: qué pasó y qué puede hacer. El `detail` del problem+json está
// escrito para un desarrollador, y un 503 no es culpa de lo que el usuario
// escribió.
function explicar(que, e, sku) {
  switch (true) {
    case e.status === 404:
      return `No encontramos el producto “${sku}”. Revisá el código o buscalo por nombre.`;
    case e.status === 503 || e.status === 502 || e.status === 504:
      return `${que}: el servicio no está disponible en este momento. Reintentá en unos segundos.`;
    case e.status === 429:
      return `${que}: demasiadas consultas seguidas. Esperá unos segundos.`;
    case e.status === 400:
      return `${que}: ${e.message}`;
    default:
      return `${que}: ${e.message}`;
  }
}

function pintarRanking(ofertas) {
  const tbody = $("ranking");
  tbody.replaceChildren();
  ofertas.forEach((o, i) => {
    const tr = document.createElement("tr");
    if (i === 0) tr.className = "mejor";
    const celdas = [
      i + 1,
      o.proveedor_nombre,
      pesos.format(o.precio_unitario),
      o.descuento_aplicado ? o.descuento_pct + " %" : "—",
      pesos.format(o.flete),
      o.stock_disponible,
      pesos.format(o.costo_total),
    ];
    celdas.forEach((c, j) => {
      const td = document.createElement("td");
      td.textContent = c;
      if (j >= 2) td.className = "num";
      tr.appendChild(td);
    });
    // Editar la oferta de este proveedor, incluidos los que vinieron del seed.
    // El ranking ya trae el id y el nombre del proveedor, que es todo lo que el
    // ABM necesita para tomar su gobierno.
    const acc = document.createElement("td");
    acc.className = "acciones-celda";
    const editar = document.createElement("button");
    editar.type = "button";
    editar.className = "secundario mini";
    editar.textContent = "Editar";
    editar.title = "Editar esta oferta desde el ABM";
    editar.addEventListener("click", () => editarOferta(o));
    acc.appendChild(editar);
    tr.appendChild(acc);
    tbody.appendChild(tr);
  });
  $("bloque-ranking").hidden = false;
}

function pintarStock(st) {
  $("st-disponible").textContent = st.disponible;
  $("st-reservado").textContent = st.reservado;
  $("st-minimo").textContent = st.minimo;
  $("bloque-stock").hidden = false;
}

$("form-reservar").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  if (!skuElegido) return;
  const cantidad = Number(new FormData(ev.target).get("cantidad"));
  const salida = $("resultado-reserva");
  salida.className = "";
  const boton = ev.target.querySelector("button");
  boton.disabled = true;
  try {
    // Una Idempotency-Key por intención de reservar. El botón queda deshabilitado
    // mientras viaja la request, así que un doble clic no reserva dos veces.
    const clave = nuevaClave();
    const r = await api("POST", "/api/v1/stock/reservas", { cuerpo: { sku: skuElegido, cantidad }, headers: { "Idempotency-Key": clave } });
    salida.textContent = `Reserva ${r.id.slice(0, 8)} · ${r.cantidad} u. de ${r.sku} · ${r.estado}`;
    salida.className = "ok";
    pintarStock(await api("GET", `/api/v1/stock/${encodeURIComponent(skuElegido)}`));
  } catch (e) {
    salida.textContent = e.message;
    salida.className = "error";
  } finally {
    boton.disabled = false;
  }
});

// =====================================================================
//  ABM
//  Catálogo (proveedores y productos) → import-service: escribe MongoDB y
//  publica el evento; responde 202 porque el efecto en el ranking, la caché y
//  el índice depende de que el consumidor lo aplique (ADR-015).
//  Stock → stock-service: sincrónico, sin evento (ADR-016).
// =====================================================================

let proveedoresABM = null;   // null = todavía no se cargó
let editando = null;         // código del proveedor en edición, o null

const CAT = "/api/v1/catalogo/proveedores";
const CATALOGO_REAL = "/api/v1/proveedores/catalogo";

// --- Panel de respuesta -------------------------------------------------
function mostrarResultado(titulo, status, datos, nota) {
  const caja = $("abm-respuesta");
  const ok = status >= 200 && status < 300;
  caja.hidden = false;
  caja.classList.toggle("ok-borde", ok);
  caja.classList.toggle("error-borde", !ok);
  const ins = $("abm-estado");
  ins.textContent = status;
  ins.className = "insignia " + (ok ? "ok" : "error");
  $("abm-titulo").textContent = titulo;
  $("abm-detalle").textContent = (datos && datos.detail) || "";
  const tieneEvento = datos && datos.evento_id;
  $("abm-evento").hidden = !tieneEvento;
  if (tieneEvento) {
    $("abm-evento-id").textContent = datos.evento_id;
    $("abm-secuencia").textContent = datos.secuencia;
    $("abm-publicado").textContent = datos.publicado ? "sí" : "no (quedó en el outbox)";
  }
  $("abm-nota").textContent = nota || "";
  caja.scrollIntoView({ behavior: "smooth", block: "nearest" });
}

function mostrarError(titulo, e) {
  mostrarResultado(titulo, e.status || 0, { detail: e.message }, e.code ? "code: " + e.code : "");
}

$("abm-cerrar").addEventListener("click", () => { $("abm-respuesta").hidden = true; });

const NOTA_202 = "Cambio registrado. Puede tardar unos segundos en verse en el ranking y en el buscador.";

// --- Proveedores --------------------------------------------------------
// cargarProveedores arma la lista de administración juntando las dos mitades
// del catálogo, que viven en servicios distintos y en bases distintas:
//
//   - proveedores-service / PostgreSQL: el catálogo que se está sirviendo. Es la
//     verdad de lo que ve un comprador, e incluye los proveedores del arranque.
//   - import-service / MongoDB: lo que el ABM declaró, con su secuencia.
//
// Ninguno de los dos alcanza solo. El ABM no conoce lo que no pasó por él, y el
// catálogo no sabe qué proveedor gobierna el ABM ni con qué código. La
// composición pasa acá, en el borde, porque un servicio no lee la base de otro.
//
// Un proveedor puede estar en los dos (gobernado), solo en el catálogo (del
// arranque, todavía sin adoptar) o solo en el ABM (recién creado, con su evento
// sin aplicar).
async function cargarProveedores() {
  const [abm, real] = await Promise.allSettled([
    api("GET", CAT),
    api("GET", CATALOGO_REAL),
  ]);

  const deABM = abm.status === "fulfilled" ? (abm.value.proveedores || []) : [];
  const deReal = real.status === "fulfilled" ? (real.value.proveedores || []) : [];

  const errores = [];
  if (abm.status === "rejected") errores.push(explicar("No se pudo leer lo que administra el ABM", abm.reason, ""));
  if (real.status === "rejected") errores.push(explicar("No se pudo leer el catálogo publicado", real.reason, ""));

  const porID = new Map();
  deReal.forEach((p) => {
    porID.set(p.id, {
      id: p.id,
      codigo: "prov-" + p.id,
      nombre: p.nombre,
      cuit: p.cuit,
      secuencia: null,
      baja: false,
      gobernado: false,
      enCatalogo: true,
      // Las ofertas publicadas ya tienen la forma de un producto del ABM.
      productos: p.ofertas || [],
    });
  });

  deABM.forEach((p) => {
    const previo = porID.get(p.id);
    if (!previo) {
      porID.set(p.id, { ...p, gobernado: true, enCatalogo: false, productos: p.productos || [] });
      return;
    }
    // Está en los dos. El código y la secuencia los manda el ABM; el CUIT, el
    // catálogo, porque el ABM lo deja vacío al adoptar.
    //
    // Y los productos los manda el catálogo, no el ABM: son las ofertas que el
    // proveedor tiene publicadas, que es lo que un comprador ve y lo que hay
    // que poder editar. El ABM solo conoce lo que pasó por él, así que uno
    // recién adoptado no declaró ninguna y mostraría la tabla vacía teniendo
    // diecisiete ofertas vivas.
    porID.set(p.id, {
      ...previo,
      codigo: p.codigo,
      nombre: p.nombre || previo.nombre,
      cuit: previo.cuit || p.cuit,
      secuencia: p.secuencia,
      baja: p.baja,
      gobernado: true,
    });
  });

  proveedoresABM = [...porID.values()].sort((a, b) => a.nombre.localeCompare(b.nombre, "es"));
  if (errores.length > 0) $("abm-detalle-error").textContent = errores.join(" · ");
  pintarProveedores();
  pintarSelect();
}

// asegurarGobernado adopta el proveedor si el ABM todavía no lo gobierna, para
// que la pantalla no obligue a un paso previo que es puro detalle de
// implementación. Devuelve el proveedor ya gobernado, o null si falló.
async function asegurarGobernado(p) {
  if (p.gobernado && !p.baja) return p;
  await api("POST", CAT, { cuerpo: { codigo: "prov-" + p.id, nombre: p.nombre, id: p.id } });
  await cargarProveedores();
  return (proveedoresABM || []).find((x) => x.id === p.id && x.gobernado && !x.baja) || null;
}

$("abm-refrescar").addEventListener("click", cargarProveedores);
$("abm-ver-bajas").addEventListener("change", pintarProveedores);

function celda(texto, clase) {
  const td = document.createElement("td");
  td.textContent = texto;
  if (clase) td.className = clase;
  return td;
}

// botonDoble pide confirmación en el mismo botón, sin modal: el primer clic lo
// convierte en "Confirmar" y el segundo ejecuta. En una demo un diálogo del
// navegador roba el foco y queda mal en el proyector.
function botonDoble(texto, clase, alConfirmar) {
  const b = document.createElement("button");
  b.type = "button";
  b.className = "secundario mini " + (clase || "");
  b.textContent = texto;
  let armado = false;
  b.addEventListener("click", async () => {
    if (!armado) {
      armado = true;
      b.textContent = "¿Confirmar?";
      setTimeout(() => { if (armado) { armado = false; b.textContent = texto; } }, 4000);
      return;
    }
    armado = false;
    b.textContent = texto;
    b.disabled = true;
    try { await alConfirmar(); } finally { b.disabled = false; }
  });
  return b;
}

function pintarProveedores() {
  const tbody = $("abm-proveedores");
  tbody.replaceChildren();
  // Un proveedor dado de baja no se borra: su documento queda en MongoDB como
  // historial del ABM (ADR-015). Por defecto no se listan, para no ensuciar la
  // tabla; el checkbox los muestra tachados.
  const todos = proveedoresABM || [];
  const vivos = $("abm-ver-bajas").checked ? todos : todos.filter((p) => !p.baja);
  $("abm-proveedores-vacio").hidden = vivos.length > 0;
  vivos.forEach((p) => {
    const tr = document.createElement("tr");
    if (p.baja) tr.className = "baja";
    tr.append(
      celda(p.codigo), celda(p.nombre), celda(p.cuit || "—"),
      celda(p.id, "num"), celda(p.secuencia == null ? "—" : p.secuencia, "num"),
      celda((p.productos || []).length, "num"),
      celda(p.baja ? "dado de baja" : (p.gobernado ? "editado acá" : "del catálogo")),
    );
    const acc = document.createElement("td");
    acc.className = "acciones-celda";
    if (!p.baja) {
      const editar = document.createElement("button");
      editar.type = "button";
      editar.className = "secundario mini";
      editar.textContent = "Editar";
      editar.addEventListener("click", () => editarProveedor(p));
      acc.appendChild(editar);
      // La baja se lleva el proveedor y todo su catálogo. Para los del catálogo
      // original —los que el ABM adoptó, con id por debajo de 1000— eso borraría
      // datos que no creó el ABM, así que no se ofrece: sus productos se dan de
      // baja de a uno en el bloque B.
      if (p.gobernado && p.id >= 1000) {
        acc.appendChild(botonDoble("Baja", "peligro", () => bajaProveedor(p.codigo)));
      } else {
        const nota = document.createElement("span");
        nota.className = "detalle";
        nota.textContent = "catálogo original";
        nota.title = "Sus productos se dan de baja de a uno, abajo: la baja completa borraría ofertas que no se declararon acá.";
        acc.appendChild(nota);
      }
    }
    tr.appendChild(acc);
    tbody.appendChild(tr);
  });
}

function pintarSelect() {
  const sel = $("abm-prov-sel");
  const previo = sel.value;
  sel.replaceChildren();
  const vacio = document.createElement("option");
  vacio.value = "";
  vacio.textContent = "— elegí un proveedor —";
  sel.appendChild(vacio);
  (proveedoresABM || []).filter((p) => !p.baja).forEach((p) => {
    const o = document.createElement("option");
    o.value = p.codigo;
    o.textContent = `${p.codigo} · ${p.nombre}`;
    sel.appendChild(o);
  });
  sel.value = previo;
  pintarProductos();
}

function editarProveedor(p) {
  editando = p.codigo;
  const f = $("form-proveedor");
  f.codigo.value = p.codigo;
  f.codigo.readOnly = true;
  f.nombre.value = p.nombre;
  f.cuit.value = p.cuit || "";
  f.id.value = "";
  f.id.disabled = true;
  $("abm-prov-titulo").textContent = `Modificar “${p.codigo}”`;
  $("abm-prov-enviar").textContent = "Guardar cambios";
  $("abm-prov-cancelar").hidden = false;
  f.scrollIntoView({ behavior: "smooth", block: "nearest" });
}

function cancelarEdicion() {
  editando = null;
  const f = $("form-proveedor");
  f.reset();
  f.codigo.readOnly = false;
  f.id.disabled = false;
  $("abm-prov-titulo").textContent = "Nuevo proveedor";
  $("abm-prov-enviar").textContent = "Dar de alta";
  $("abm-prov-cancelar").hidden = true;
}

$("abm-prov-cancelar").addEventListener("click", cancelarEdicion);

$("form-proveedor").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const f = new FormData(ev.target);
  const codigo = String(f.get("codigo")).trim();
  const nombre = String(f.get("nombre")).trim();
  const cuit = String(f.get("cuit")).trim();
  const boton = $("abm-prov-enviar");
  boton.disabled = true;
  try {
    let r;
    if (editando) {
      r = await api("PUT", `${CAT}/${encodeURIComponent(editando)}`, { cuerpo: { nombre, cuit }, conEstado: true });
      mostrarResultado(`Proveedor “${editando}” modificado`, r.status, r.datos, NOTA_202);
      cancelarEdicion();
    } else {
      const cuerpo = { codigo, nombre, cuit };
      const id = Number(f.get("id"));
      if (id > 0) cuerpo.id = id;
      r = await api("POST", CAT, { cuerpo, conEstado: true });
      mostrarResultado(`Proveedor “${codigo}” dado de alta`, r.status, r.datos,
        NOTA_202 + " Agregale un producto en el bloque B para que aparezca en el ranking.");
      ev.target.reset();
      $("abm-prov-sel").value = codigo;
    }
    await cargarProveedores();
    if (!editando) $("abm-prov-sel").value = codigo;
    pintarProductos();
  } catch (e) {
    mostrarError("No se pudo guardar el proveedor", e);
  } finally {
    boton.disabled = false;
  }
});

async function bajaProveedor(codigo) {
  try {
    const r = await api("DELETE", `${CAT}/${encodeURIComponent(codigo)}`, { conEstado: true });
    mostrarResultado(`Proveedor “${codigo}” dado de baja`, r.status, r.datos,
      NOTA_202 + " Se dieron de baja también sus productos.");
    await cargarProveedores();
  } catch (e) {
    mostrarError("No se pudo dar de baja el proveedor", e);
  }
}

// --- Productos del proveedor elegido ------------------------------------
$("abm-prov-sel").addEventListener("change", pintarProductos);

function proveedorElegido() {
  const c = $("abm-prov-sel").value;
  return (proveedoresABM || []).find((p) => p.codigo === c) || null;
}

function pintarProductos() {
  const p = proveedorElegido();
  const tbody = $("abm-productos");
  tbody.replaceChildren();
  $("abm-productos-caja").hidden = !p || (p.productos || []).length === 0;
  if (!p) return;
  (p.productos || []).forEach((pr) => {
    const tr = document.createElement("tr");
    tr.append(
      celda(pr.sku), celda(pr.nombre), celda(pr.categoria),
      celda(pesos.format(pr.precio_unitario), "num"),
      celda(pr.descuento_pct ? pr.descuento_pct + " %" : "—", "num"),
      celda(pesos.format(pr.flete), "num"),
      celda(pr.stock_disponible, "num"),
    );
    const acc = document.createElement("td");
    acc.className = "acciones-celda";
    const editar = document.createElement("button");
    editar.type = "button";
    editar.className = "secundario mini";
    editar.textContent = "Editar";
    editar.addEventListener("click", () => cargarProductoEnForm(pr));
    acc.append(editar, botonDoble("Baja", "peligro", () => bajaProducto(p.codigo, pr.sku)));
    tr.appendChild(acc);
    tbody.appendChild(tr);
  });
}

function cargarProductoEnForm(pr) {
  const f = $("form-producto");
  f.sku.value = pr.sku;
  f.nombre.value = pr.nombre;
  f.categoria.value = pr.categoria;
  f.unidad.value = pr.unidad || "";
  f.precio_unitario.value = pr.precio_unitario;
  f.descuento_pct.value = pr.descuento_pct || 0;
  f.cantidad_minima_descuento.value = pr.cantidad_minima_descuento || 0;
  f.flete.value = pr.flete || 0;
  f.stock_disponible.value = pr.stock_disponible;
  $("abm-prod-titulo").textContent = `Modificar “${pr.sku}”`;
  f.scrollIntoView({ behavior: "smooth", block: "nearest" });
}

$("form-producto").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const p = proveedorElegido();
  if (!p) { mostrarResultado("Falta el proveedor", 400, { detail: "Elegí un proveedor en el desplegable de arriba." }, ""); return; }
  const f = new FormData(ev.target);
  const sku = String(f.get("sku")).trim();
  const cuerpo = {
    nombre: String(f.get("nombre")).trim(),
    categoria: String(f.get("categoria")).trim(),
    unidad: String(f.get("unidad")).trim() || "unidad",
    precio_unitario: Number(f.get("precio_unitario")),
    descuento_pct: Number(f.get("descuento_pct")),
    cantidad_minima_descuento: Number(f.get("cantidad_minima_descuento")),
    flete: Number(f.get("flete")),
    stock_disponible: Number(f.get("stock_disponible")),
  };
  const boton = ev.target.querySelector('button[type="submit"]');
  boton.disabled = true;
  try {
    // Si el proveedor viene del catálogo del arranque, el ABM tiene que
    // gobernarlo antes de poder publicar un cambio suyo. Pasa acá y no se le
    // pide al usuario: desde la pantalla es un solo "guardar".
    const g = await asegurarGobernado(p);
    if (!g) { mostrarResultado("No se pudo preparar el proveedor", 409, { detail: "Volvé a intentar en unos segundos." }, ""); return; }
    const r = await api("PUT", `${CAT}/${encodeURIComponent(g.codigo)}/productos/${encodeURIComponent(sku)}`,
      { cuerpo, conEstado: true });
    mostrarResultado(`Producto “${sku}” guardado en “${g.nombre}”`, r.status, r.datos, NOTA_202);
    $("abm-prod-titulo").textContent = "Alta o modificación de producto";
    await cargarProveedores();
    $("abm-prov-sel").value = g.codigo;
    pintarProductos();
  } catch (e) {
    mostrarError("No se pudo guardar el producto", e);
  } finally {
    boton.disabled = false;
  }
});

async function bajaProducto(codigo, sku) {
  try {
    const p = (proveedoresABM || []).find((x) => x.codigo === codigo);
    const g = p ? await asegurarGobernado(p) : null;
    const destino = g ? g.codigo : codigo;
    const r = await api("DELETE", `${CAT}/${encodeURIComponent(destino)}/productos/${encodeURIComponent(sku)}`, { conEstado: true });
    mostrarResultado(`Producto “${sku}” dado de baja`, r.status, r.datos,
      NOTA_202 + " Si ningún otro proveedor lo ofrece, el producto deja de estar disponible.");
    await cargarProveedores();
  } catch (e) {
    mostrarError("No se pudo dar de baja el producto", e);
  }
}

// editarOferta lleva una fila del ranking al ABM. Si ese proveedor todavía no
// está gobernado por el ABM —los 10 del seed y FAV no lo están— primero lo
// adopta declarando su `id`, que es el mismo que devuelve el ranking. El CUIT no
// hace falta: el upsert del consumidor conserva el que ya está en PostgreSQL.
async function editarOferta(oferta) {
  document.querySelector('.pestana[data-vista="administrar"]').click();
  if (proveedoresABM === null) await cargarProveedores();

  const p = (proveedoresABM || []).find((x) => x.id === oferta.proveedor_id && !x.baja);
  if (!p) {
    mostrarResultado("Ese proveedor no está en el catálogo", 404,
      { detail: "Actualizá la lista de arriba y volvé a intentar." }, "");
    return;
  }

  $("abm-prov-sel").value = p.codigo;
  pintarProductos();

  const guardado = (p.productos || []).find((x) => x.sku === skuElegido);
  if (guardado) {
    cargarProductoEnForm(guardado);
    $("abm-prod-titulo").textContent = `Modificar “${skuElegido}” de ${p.nombre}`;
  } else {
    const f = $("form-producto");
    f.sku.value = skuElegido;
    f.nombre.value = elegido ? elegido.nombre : skuElegido;
    f.categoria.value = "";
    f.unidad.value = "unidad";
    f.precio_unitario.value = oferta.precio_unitario;
    f.descuento_pct.value = oferta.descuento_pct || 0;
    f.cantidad_minima_descuento.value = 0;
    f.flete.value = oferta.flete || 0;
    f.stock_disponible.value = oferta.stock_disponible;
    $("abm-prod-titulo").textContent = `Editar “${skuElegido}” de ${p.nombre}`;
    f.scrollIntoView({ behavior: "smooth", block: "nearest" });
  }
}

// --- ABM de stock (sincrónico, sin evento) ------------------------------
const STK = "/api/v1/stock/productos";

function pintarStockABM(st) {
  $("abm-stock-sku").textContent = st.sku;
  $("abm-stock-disp").textContent = st.disponible;
  $("abm-stock-res").textContent = st.reservado;
  $("abm-stock-min").textContent = st.minimo;
  $("abm-stock-cifras").hidden = false;
}

async function operarStock(op, boton) {
  const f = new FormData($("form-stock"));
  const sku = String(f.get("sku")).trim();
  const disponible = Number(f.get("disponible"));
  const minimo = Number(f.get("minimo"));
  if (!sku) { mostrarResultado("Falta el SKU", 400, { detail: "El SKU es obligatorio." }, ""); return; }
  if (boton) boton.disabled = true;
  try {
    if (op === "alta") {
      const r = await api("POST", STK, { cuerpo: { sku, disponible, minimo }, conEstado: true });
      mostrarResultado(`Stock de “${sku}” dado de alta`, r.status, r.datos,
        "El stock queda disponible en el acto. Las unidades reservadas arrancan en 0.");
      pintarStockABM(r.datos);
    } else if (op === "modificar") {
      const r = await api("PUT", `${STK}/${encodeURIComponent(sku)}`, { cuerpo: { disponible, minimo }, conEstado: true });
      mostrarResultado(`Stock de “${sku}” modificado`, r.status, r.datos,
        "Las unidades reservadas no se modifican: solo las mueven las reservas.");
      pintarStockABM(r.datos);
    } else if (op === "consultar") {
      const r = await api("GET", `/api/v1/stock/${encodeURIComponent(sku)}`, { conEstado: true });
      mostrarResultado(`Stock de “${sku}”`, r.status, r.datos, "");
      pintarStockABM(r.datos);
    } else if (op === "baja") {
      const r = await api("DELETE", `${STK}/${encodeURIComponent(sku)}`, { conEstado: true });
      mostrarResultado(`Stock de “${sku}” dado de baja`, r.status, r.datos,
        "No se puede dar de baja un producto con unidades reservadas o con movimientos registrados.");
      $("abm-stock-cifras").hidden = true;
    }
  } catch (e) {
    mostrarError("No se pudo operar sobre el stock", e);
  } finally {
    if (boton) boton.disabled = false;
  }
}

$("form-stock").addEventListener("submit", (ev) => {
  ev.preventDefault();
  operarStock("alta", ev.target.querySelector('button[type="submit"]'));
});

document.querySelectorAll('#form-stock button[data-op]').forEach((b) => {
  if (b.type === "submit") return;
  b.addEventListener("click", () => operarStock(b.dataset.op, b));
});

// Arranque: sesión previa si sigue vigente.
const previa = sesion.leer();
if (previa && previa.vence > Date.now()) { actual = previa; mostrar(true); } else { mostrar(false); }

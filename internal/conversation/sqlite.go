package conversation

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"
	_ "modernc.org/sqlite" // driver SQLite en Go puro (sin CGO)
)

// convTTL es cuánto se conserva una conversación inactiva. Al leer se ignoran los turnos
// más viejos y una limpieza perezosa los borra en cada escritura.
const convTTL = 24 * time.Hour

// sqliteStore implementa Store sobre un archivo SQLite. El estado persiste en disco
// (sobrevive reinicios) sin necesidad de un servidor aparte. Apto para una instancia;
// para varias máquinas compartiendo estado haría falta Redis o Postgres.
type sqliteStore struct {
	db       *sql.DB
	auditTTL time.Duration // retención del message_log (auditoría de conversaciones)
}

// NewSQLiteStore abre (o crea) la base en dbPath, activa WAL y prepara el esquema. `auditDays`
// es cuántos días se conserva el registro de auditoría (message_log).
func NewSQLiteStore(dbPath string, auditDays int) (Store, error) {
	if auditDays <= 0 {
		auditDays = 15
	}
	if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	// _busy_timeout evita errores "database is locked" bajo escrituras concurrentes.
	// wal_autocheckpoint baja el umbral de volcado del WAL a la base (el default son 1000
	// páginas). El bot escribe muy seguido y siempre sobre las MISMAS páginas -cada mensaje
	// toca message_log y activity-, así que el WAL crece por número de escrituras, no por
	// volumen de datos: en prod llegó a 4 MB con una base de 300 KB. El checkpoint automático
	// es "passive" y se rinde en silencio si alguien está leyendo, cosa que aquí pasa
	// constantemente. Con el umbral más bajo lo intenta mucho antes y encuentra la ventana.
	// 400 páginas (~1.6 MB) es el punto medio: con 200 el checkpoint entra tan seguido que se
	// paga I/O de más sin ganar nada, y con el default de 1000 el WAL ya se había ido a 4 MB.
	db, err := sql.Open("sqlite", dbPath+
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(400)")
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		return nil, err
	}
	// Una sola conexión de escritura: SQLite serializa las escrituras igual, y así se evita que
	// varias conexiones abiertas mantengan al checkpoint sin poder completarse nunca.
	db.SetMaxOpenConns(1)

	schema := `
CREATE TABLE IF NOT EXISTS turns (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    phone      TEXT    NOT NULL,
    role       TEXT    NOT NULL,
    content    TEXT    NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_turns_phone ON turns(phone, id);

CREATE TABLE IF NOT EXISTS locations (
    phone      TEXT    PRIMARY KEY,
    latitude   REAL    NOT NULL,
    longitude  REAL    NOT NULL,
    updated_at INTEGER NOT NULL
);

-- Credenciales y tokens georoutes por cliente. Son durables (no expiran como el historial):
-- la cuenta del cliente en el backend es permanente. Los JWT se cachean para reutilización.
CREATE TABLE IF NOT EXISTS accounts (
    phone      TEXT    PRIMARY KEY,
    username   TEXT    NOT NULL,
    password   TEXT    NOT NULL,
    user_id    INTEGER,
    jwt        TEXT,
    refresh    TEXT,
    created_at INTEGER NOT NULL
);

-- Datos personales del cliente (cédula, nombre, correo). Durables: se guardan tras el
-- primer pedido para no volver a pedírselos en pedidos siguientes.
CREATE TABLE IF NOT EXISTS profiles (
    phone          TEXT    PRIMARY KEY,
    identificacion TEXT,
    nombres        TEXT,
    correo         TEXT,
    updated_at     INTEGER NOT NULL
);

-- Último pedido exitoso del cliente. Durable: se guarda tras cada pedido para ofrecerle
-- repetir lo mismo cuando vuelve (producto, color, cantidad y fecha legible).
CREATE TABLE IF NOT EXISTS last_orders (
    phone      TEXT    PRIMARY KEY,
    producto   TEXT,
    color      TEXT,
    cantidad   INTEGER,
    fecha      TEXT,
    updated_at INTEGER NOT NULL
);

-- Marca de última actividad del cliente (unix). Para delimitar sesiones por inactividad.
CREATE TABLE IF NOT EXISTS activity (
    phone      TEXT    PRIMARY KEY,
    last_at    INTEGER NOT NULL
);

-- Pedido en pausa a la espera de verificación OTP. Transitorio: se guarda cuando el bot
-- pide el código y se limpia al validarlo (o al concretar/derivar).
CREATE TABLE IF NOT EXISTS order_drafts (
    phone      TEXT    PRIMARY KEY,
    color      TEXT,
    cantidad   INTEGER,
    updated_at INTEGER NOT NULL
);

-- Cuentas pendientes de verificación OTP. Transitorias: se guardan cuando el bot
-- solicita el código de verificación y se limpian al validarlo.
CREATE TABLE IF NOT EXISTS pending_verif (
    phone      TEXT    PRIMARY KEY,
    username   TEXT    NOT NULL,
    password   TEXT    NOT NULL,
    user_id    INTEGER,
    jwt        TEXT,
    refresh    TEXT,
    created_at INTEGER NOT NULL
);

-- Pedidos entregados pendientes de calificación del conductor. Transitorios: se guardan
-- cuando el backend avisa que el conductor finalizó y se limpian cuando el cliente califica.
CREATE TABLE IF NOT EXISTS pending_rating (
    phone      TEXT    PRIMARY KEY,
    pedido_id  INTEGER NOT NULL,
    conductor  TEXT,
    created_at INTEGER NOT NULL
);

-- Pedidos del FLUJO MANUAL (posible conductor / verificado sin app) pendientes de que el bot le
-- pregunte al cliente si ya se los entregaron. Se persiste (no solo en la goroutine en memoria)
-- para sobrevivir un reinicio del bot: al arrancar se re-agendan los que aún no se preguntaron.
--   preguntar_en: unix ts en que toca preguntar (~30 min tras confirmar el pedido).
--   preguntado:   1 si la pregunta ya salió y se espera la respuesta Sí/No del cliente.
CREATE TABLE IF NOT EXISTS pending_delivery (
    phone           TEXT    PRIMARY KEY,
    pedido_id       INTEGER NOT NULL,
    conductor       TEXT,
    modo_datos      TEXT,
    preguntar_en    INTEGER NOT NULL,
    preguntado      INTEGER NOT NULL DEFAULT 0,
    espera_ya_llego INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL
);

-- Mapa pedido_id -> teléfono de WhatsApp con el que se hizo el pedido. Sirve para contactar
-- al cliente por el número correcto cuando el backend avisa que se entregó (calificación).
CREATE TABLE IF NOT EXISTS order_phone (
    pedido_id  INTEGER PRIMARY KEY,
    phone      TEXT    NOT NULL,
    created_at INTEGER NOT NULL
);
-- Pedido ACTIVO por teléfono (el último creado). Sirve para cancelarlo si el cliente lo pide.
CREATE TABLE IF NOT EXISTS active_pedido (
    phone      TEXT    PRIMARY KEY,
    pedido_id  INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);
-- Pedido esperando conductor (el cliente eligió esperar ~5 min). Se guarda como JSON para
-- reintentar la asignación; se limpia al asignar, cancelar o expirar.
CREATE TABLE IF NOT EXISTS pending_wait (
    phone      TEXT    PRIMARY KEY,
    data       TEXT    NOT NULL,
    created_at INTEGER NOT NULL
);

-- Registro de AUDITORÍA de conversaciones (durable). Guarda TODO lo dicho en un chat (mensajes del
-- cliente, del bot, notificaciones del sistema y respuestas manuales). NO lo borra ClearHistory; se
-- purga solo por retención (AUDIT_LOG_DAYS). Es aparte del historial del bot (tabla turns).
CREATE TABLE IF NOT EXISTS message_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    phone      TEXT    NOT NULL,
    role       TEXT    NOT NULL,
    content    TEXT    NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_msglog_phone ON message_log(phone, id);
CREATE INDEX IF NOT EXISTS idx_msglog_created ON message_log(created_at);

-- Control del chat: modo "bot" (responde el bot) o "human" (control manual desde la web).
-- Hasta cuando se leyo cada chat desde el panel. Sirve para marcar en negrita los que
-- tienen mensajes del cliente sin ver, como en WhatsApp. Es por CHAT, no por operador: el
-- panel lo usa un equipo chico y lo que importa es que alguien ya lo haya visto.
-- Direccion legible de la ultima ubicacion del cliente ("Mariscal Sucre 1203, San Blas").
-- Va en tabla aparte y no como columna de locations porque el bot no tiene forma de agregar
-- columnas a tablas que ya existen: solo crea las que faltan.
CREATE TABLE IF NOT EXISTS location_labels (
    phone      TEXT    PRIMARY KEY,
    direccion  TEXT    NOT NULL,
    updated_at INTEGER NOT NULL
);

-- Pedido en pausa esperando que el cliente CONFIRME la direccion. Sin esto, un cliente que
-- vuelve dias despues recibiria su gas donde estaba la vez pasada.
CREATE TABLE IF NOT EXISTS pending_address (
    phone      TEXT    PRIMARY KEY,
    color      TEXT,
    cantidad   INTEGER,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS chat_read (
    phone   TEXT    PRIMARY KEY,
    read_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS chat_control (
    phone      TEXT    PRIMARY KEY,
    mode       TEXT    NOT NULL,
    updated_at INTEGER NOT NULL
);

-- Chats en manos del AGENTE del backend (24/12): el agente le escribió al cliente por el bot y lo que el
-- cliente conteste se le pasa al backend hasta 'hasta' (epoch).
CREATE TABLE IF NOT EXISTS agente_chat (
    phone TEXT    PRIMARY KEY,
    hasta INTEGER NOT NULL
);

-- Entregas PROGRAMADAS (cliente escribió fuera de horario y agendó una hora). El scheduler
-- las revisa y a la hora propuesta escribe al cliente para confirmar el pedido.
CREATE TABLE IF NOT EXISTS scheduled_orders (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    phone           TEXT    NOT NULL,
    identificacion  TEXT,
    nombres         TEXT,
    idcategoria     INTEGER,
    idproducto      INTEGER,
    idcolor         INTEGER,
    cantidad        INTEGER,
    idtipopago      INTEGER,
    producto_nombre TEXT,
    color_nombre    TEXT,
    latitude        REAL,
    longitude       REAL,
    hora_propuesta  INTEGER NOT NULL,
    estado          TEXT    NOT NULL DEFAULT 'pendiente',
    confirm_sent_at INTEGER,
    created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sched_estado ON scheduled_orders(estado, hora_propuesta);

-- Tickets de SOPORTE (escalaciones del bot). Durables: NO se purgan (histórico de casos).
CREATE TABLE IF NOT EXISTS tickets (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    phone      TEXT    NOT NULL,
    motivo     TEXT,
    resumen    TEXT,
    estado     TEXT    NOT NULL DEFAULT 'abierto',
    solucion   TEXT,
    created_at INTEGER NOT NULL,
    closed_at  INTEGER
);
CREATE INDEX IF NOT EXISTS idx_tickets_estado ON tickets(estado, id);

-- Hilo de Telegram por cliente (grupo de alertas con Temas). Guarda el message_thread_id que
-- devuelve createForumTopic para reusarlo: sin esto el bot abriria un hilo nuevo en cada aviso.
-- avisado_at es la ultima vez que se notifico el INICIO de una conversacion, para mandar un
-- solo aviso por sesion (ver SessionGap) en vez de uno por mensaje.
CREATE TABLE IF NOT EXISTS telegram_threads (
    phone      TEXT    PRIMARY KEY,
    thread_id  INTEGER NOT NULL,
    avisado_at INTEGER NOT NULL DEFAULT 0,
    sondeo_at  INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);

-- Ficha del pedido que el cliente va armando en la conversación (color, cantidad, hora), para
-- que el código no tenga que adivinarla releyendo el chat. Vive lo que la sesión (SessionGap).
CREATE TABLE IF NOT EXISTS pedido_en_curso (
    phone      TEXT    PRIMARY KEY,
    color      TEXT    NOT NULL DEFAULT '',
    cantidad   INTEGER NOT NULL DEFAULT 0,
    hora       TEXT    NOT NULL DEFAULT '',
    flujo      TEXT    NOT NULL DEFAULT 'inmediato',
    updated_at INTEGER NOT NULL
);

-- Respuesta del cliente a las políticas de protección de datos, por TELÉFONO: se le pregunta
-- antes de pedirle la cédula, así que el número es la única llave que existe en ese momento.
-- El registro definitivo va al backend por cédula (ProteccionDatos).
--
-- DURABLE, no en memoria: es la prueba de que dio o negó su permiso. Un reinicio del bot no
-- puede borrar un consentimiento legal ni hacer que se le vuelva a preguntar a quien ya
-- respondió. Por lo mismo NO la toca ClearHistory ni el cierre de ciclo.
CREATE TABLE IF NOT EXISTS consentimiento_pdp (
    phone        TEXT    PRIMARY KEY,
    acepta       INTEGER NOT NULL,          -- 1 aceptó, 0 se negó
    fecha        INTEGER NOT NULL,          -- cuándo respondió (parte del registro legal)
    sincronizado INTEGER NOT NULL DEFAULT 0 -- ya se registró en el backend por cédula
);

-- A quién se le mandó el menú y todavía no responde. Tabla SEPARADA de la anterior, no una
-- columna "acepta = NULL": si un NULL se leyera como 0, el cliente quedaría marcado como que
-- NEGÓ el permiso sin haber dicho nada, y bloqueado para siempre. Ese error no puede existir.
--
-- Durable porque el bot puede reiniciarse entre el menú y el "Sí": sin esto, su respuesta se
-- iría al modelo en vez de resolverse en código.
CREATE TABLE IF NOT EXISTS consentimiento_pendiente (
    phone      TEXT PRIMARY KEY,
    created_at INTEGER NOT NULL
);

-- Tarjeta de estado del cliente en el grupo de Telegram: UN mensaje que se va editando
-- ("Escribió → Pidió gas → Registrado #942 → Entregado ✅") en vez de cuatro avisos sueltos.
--
-- Durable porque para EDITAR un mensaje de Telegram hace falta su message_id: si se perdiera al
-- reiniciar, el bot abriría una tarjeta nueva a mitad del pedido y el grupo vería dos.
-- A quién se le mandó el menú de horas y todavía no elige.
CREATE TABLE IF NOT EXISTS eligiendo_hora (
    phone      TEXT PRIMARY KEY,
    created_at INTEGER NOT NULL
);

-- Cuándo se le invitó por última vez a descargar la app (aviso de entrega, máx. 1 cada 30 días).
CREATE TABLE IF NOT EXISTS invitacion_app (
    phone      TEXT PRIMARY KEY,
    enviada_en INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS tarjeta_estado (
    phone      TEXT    PRIMARY KEY,
    message_id INTEGER NOT NULL DEFAULT 0,
    thread_id  INTEGER NOT NULL DEFAULT 0,
    etapa      INTEGER NOT NULL DEFAULT 0,
    detalle    TEXT    NOT NULL DEFAULT '',
    pedido_id  INTEGER NOT NULL DEFAULT 0,
    error      TEXT    NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL
);`
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if err := agregarColumnasNuevas(db); err != nil {
		db.Close()
		return nil, err
	}
	st := &sqliteStore{db: db, auditTTL: time.Duration(auditDays) * 24 * time.Hour}
	st.arrancarCheckpoints()
	return st, nil
}

// agregarColumnasNuevas añade columnas a tablas que YA EXISTEN en la base de producción.
//
// El esquema de arriba usa CREATE TABLE IF NOT EXISTS: en una base ya creada no se aplica, así
// que una columna nueva escrita ahí NO existiría en producción y toda lectura de esa tabla
// fallaría al arrancar. Por eso los ALTER van aquí, uno por columna e IDEMPOTENTES: si la
// columna ya está, SQLite devuelve "duplicate column name" y se ignora.
func agregarColumnasNuevas(db *sql.DB) error {
	// tabla -> columnas con su definición. Añadir aquí toda columna nueva sobre tabla existente.
	nuevas := map[string][]string{
		"last_orders": {
			"latitude REAL NOT NULL DEFAULT 0",
			"longitude REAL NOT NULL DEFAULT 0",
			"alias TEXT NOT NULL DEFAULT ''",
			"direccion TEXT NOT NULL DEFAULT ''",
			// Líneas del pedido multicolor (Fase C1), como JSON. Vacío = un solo color (los
			// campos clásicos producto/color/cantidad siguen siendo la verdad en ese caso).
			"items TEXT NOT NULL DEFAULT ''",
		},
		"profiles": {
			"perfil_whatsapp TEXT NOT NULL DEFAULT ''",
		},
		"pedido_en_curso": {
			// Líneas ya cerradas de la ficha multicolor (Fase C1), como JSON.
			"items TEXT NOT NULL DEFAULT ''",
		},
		"pending_address": {
			// Pedido multicolor completo en pausa por confirmación de dirección (C1), como JSON.
			"items TEXT NOT NULL DEFAULT ''",
		},
		"active_pedido": {
			// Enlace de seguimiento del pedido VIVO. Va en esta tabla a propósito: el DELETE de
			// ClearActivePedido se lo lleva, así que un enlace nunca sobrevive a su pedido.
			"seguimiento TEXT NOT NULL DEFAULT ''",
		},
	}
	for tabla, columnas := range nuevas {
		for _, col := range columnas {
			_, err := db.Exec("ALTER TABLE " + tabla + " ADD COLUMN " + col)
			if err != nil && !strings.Contains(err.Error(), "duplicate column name") {
				return fmt.Errorf("agregando %s a %s: %w", col, tabla, err)
			}
		}
	}
	return nil
}

// arrancarCheckpoints fuerza cada 10 minutos un checkpoint TRUNCATE, que vuelca el WAL a la base
// y deja el archivo en cero.
//
// El automático no basta por sí solo: es PASSIVE, o sea que si hay alguien leyendo se rinde en
// silencio y lo reintenta más tarde. El bot lee y escribe todo el tiempo (el panel refresca la
// lista cada 8 s y el chat abierto cada segundo), así que puede no encontrar la ventana en horas
// -en prod el WAL llegó a 4 MB con una base de 300 KB, con UN solo checkpoint en 4 horas-.
// TRUNCATE sí espera a que los lectores terminen, y 10 minutos es suficientemente espaciado para
// no competir con el tráfico.
//
// Best-effort: si un ciclo falla se loguea y se sigue; el siguiente lo intenta de nuevo.
func (s *sqliteStore) arrancarCheckpoints() {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[sqlite] panic recuperado en el checkpoint: %v", r)
			}
		}()
		for range time.Tick(10 * time.Minute) {
			var fila, movidas, puestas int
			if err := s.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&fila, &movidas, &puestas); err != nil {
				log.Printf("[sqlite] checkpoint: %v", err)
				continue
			}
			if fila != 0 { // 1 = no pudo completarse (algún lector seguía activo)
				log.Printf("[sqlite] checkpoint incompleto (paginas en WAL: %d)", movidas)
			}
		}
	}()
}

// LogMessage añade una línea al registro de auditoría y purga (perezosamente) lo más viejo que la
// retención. Roles: "user" (cliente), "model" (bot), "system" (notificación), "human" (manual).
func (s *sqliteStore) LogMessage(phone, role, content string) {
	if _, err := s.db.Exec(
		`INSERT INTO message_log(phone, role, content, created_at) VALUES(?, ?, ?, ?)`,
		phone, role, content, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] LogMessage %s: %v", phone, err)
		return
	}
	minTime := time.Now().Add(-s.auditTTL).Unix()
	if _, err := s.db.Exec(`DELETE FROM message_log WHERE created_at < ?`, minTime); err != nil {
		log.Printf("[sqlite] purga message_log: %v", err)
	}
}

// GetConversation devuelve las últimas `limit` líneas de auditoría de un chat, en orden cronológico.
func (s *sqliteStore) GetConversation(phone string, limit int) []LoggedMessage {
	if limit <= 0 {
		limit = 300
	}
	rows, err := s.db.Query(`
        SELECT role, content, created_at FROM (
            SELECT id, role, content, created_at FROM message_log
            WHERE phone = ? ORDER BY id DESC LIMIT ?
        ) ORDER BY id ASC`, phone, limit)
	if err != nil {
		log.Printf("[sqlite] GetConversation %s: %v", phone, err)
		return nil
	}
	defer rows.Close()
	var out []LoggedMessage
	for rows.Next() {
		var m LoggedMessage
		if err := rows.Scan(&m.Role, &m.Content, &m.CreatedAt); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out
}

// ListConversations lista los chats con actividad reciente (último mensaje) + su modo.
func (s *sqliteStore) ListConversations(limit int) []ConversationSummary {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`
        SELECT m.phone, m.content, m.created_at, m.role FROM message_log m
        JOIN (SELECT phone, MAX(id) AS mid FROM message_log GROUP BY phone) t ON t.mid = m.id
        ORDER BY m.created_at DESC LIMIT ?`, limit)
	if err != nil {
		log.Printf("[sqlite] ListConversations: %v", err)
		return nil
	}
	var out []ConversationSummary
	for rows.Next() {
		var c ConversationSummary
		if err := rows.Scan(&c.Phone, &c.LastMessage, &c.LastAt, &c.LastRole); err != nil {
			continue
		}
		out = append(out, c)
	}
	rows.Close()
	// El modo y las banderas se consultan aparte (evita anidar queries mientras se itera el
	// cursor). Son consultas por indice sobre tablas chicas: no pesan.
	for i := range out {
		out[i].Mode = s.GetChatMode(out[i].Phone)
		out[i].Programado = s.tienePendiente(`
            SELECT 1 FROM scheduled_orders WHERE phone = ? AND estado IN ('pendiente','confirmando') LIMIT 1`,
			out[i].Phone)
		out[i].EnEspera = s.tienePendiente(`
            SELECT 1 FROM pending_wait WHERE phone = ? LIMIT 1`, out[i].Phone)
		// Su pedido quedo sin conductor: lo dice el ticket que abre el backend, que sigue
		// abierto hasta que alguien lo resuelve. Asi la pestana se vacia sola al gestionarlo.
		out[i].NoAsignado = s.tienePendiente(`
            SELECT 1 FROM tickets WHERE phone = ? AND estado = 'abierto'
              AND motivo LIKE 'Pedido sin conductor%' LIMIT 1`, out[i].Phone)
		// Hay algun mensaje DEL CLIENTE posterior a la ultima vez que se abrio el chat.
		out[i].NoLeido = s.tienePendiente(`
            SELECT 1 FROM message_log m
            LEFT JOIN chat_read r ON r.phone = m.phone
            WHERE m.phone = ? AND m.role = 'user'
              AND m.created_at > COALESCE(r.read_at, 0) LIMIT 1`, out[i].Phone)
	}
	return out
}

// tienePendiente devuelve true si la consulta (que debe seleccionar 1 columna) trae alguna fila.
// Best-effort: ante cualquier error responde false, para no romper el listado del panel.
func (s *sqliteStore) tienePendiente(query string, args ...any) bool {
	var x int
	if err := s.db.QueryRow(query, args...).Scan(&x); err != nil {
		return false
	}
	return true
}

// ListScheduled lista las entregas agendadas para el panel de Pedidos, de la mas proxima a la
// mas lejana. Sin filtro de estado devuelve todas.
func (s *sqliteStore) ListScheduled(estado string, limit int) []ScheduledOrder {
	if limit <= 0 {
		limit = 200
	}
	query := `
        SELECT id, phone, identificacion, nombres, idcategoria, idproducto, idcolor, cantidad,
               idtipopago, producto_nombre, color_nombre, latitude, longitude, hora_propuesta,
               estado, confirm_sent_at, created_at
        FROM scheduled_orders`
	args := []any{}
	if estado != "" {
		query += " WHERE estado = ?"
		args = append(args, estado)
	}
	query += " ORDER BY hora_propuesta ASC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		log.Printf("[sqlite] ListScheduled: %v", err)
		return nil
	}
	defer rows.Close()
	var out []ScheduledOrder
	for rows.Next() {
		var o ScheduledOrder
		// confirm_sent_at es NULL mientras no se le haya escrito al cliente, o sea en TODOS los
		// agendados que aun no llegan a su hora. Leerlo como int64 pelado fallaba y la fila se
		// saltaba en silencio: el panel mostraba 1 agendado cuando habia 3.
		var confirmado sql.NullInt64
		if err := rows.Scan(&o.ID, &o.Phone, &o.Identificacion, &o.Nombres, &o.IDCategoria,
			&o.IDProducto, &o.IDColor, &o.Cantidad, &o.IDTipoPago, &o.ProductoNombre,
			&o.ColorNombre, &o.Latitude, &o.Longitude, &o.HoraPropuesta, &o.Estado,
			&confirmado, &o.CreatedAt); err != nil {
			log.Printf("[sqlite] ListScheduled scan: %v", err)
			continue
		}
		o.ConfirmSentAt = confirmado.Int64
		out = append(out, o)
	}
	return out
}

// CancelScheduled borra las entregas agendadas del cliente que todavia no se cumplieron.
// Se BORRAN en vez de marcarlas: el bot le dice al cliente que quedo cancelada, y una fila que
// sigue viva reaparece en el panel y le dispara el mensaje de confirmacion a su hora.
func (s *sqliteStore) CancelScheduled(phone string) int {
	res, err := s.db.Exec(`
        DELETE FROM scheduled_orders WHERE phone = ? AND estado IN (?, ?)`,
		phone, SchedulePendiente, ScheduleConfirmando)
	if err != nil {
		log.Printf("[sqlite] CancelScheduled %s: %v", phone, err)
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}

func (s *sqliteStore) CreateScheduled(o ScheduledOrder) int64 {
	res, err := s.db.Exec(`
        INSERT INTO scheduled_orders(phone, identificacion, nombres, idcategoria, idproducto,
            idcolor, cantidad, idtipopago, producto_nombre, color_nombre, latitude, longitude,
            hora_propuesta, estado, created_at)
        VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		o.Phone, o.Identificacion, o.Nombres, o.IDCategoria, o.IDProducto, o.IDColor,
		o.Cantidad, o.IDTipoPago, o.ProductoNombre, o.ColorNombre, o.Latitude, o.Longitude,
		o.HoraPropuesta, SchedulePendiente, time.Now().Unix())
	if err != nil {
		log.Printf("[sqlite] CreateScheduled %s: %v", o.Phone, err)
		return 0
	}
	id, _ := res.LastInsertId()
	return id
}

func (s *sqliteStore) scanScheduled(rows *sql.Rows) []ScheduledOrder {
	var out []ScheduledOrder
	for rows.Next() {
		var o ScheduledOrder
		if err := rows.Scan(&o.ID, &o.Phone, &o.Identificacion, &o.Nombres, &o.IDCategoria,
			&o.IDProducto, &o.IDColor, &o.Cantidad, &o.IDTipoPago, &o.ProductoNombre,
			&o.ColorNombre, &o.Latitude, &o.Longitude, &o.HoraPropuesta, &o.Estado,
			&o.ConfirmSentAt, &o.CreatedAt); err != nil {
			continue
		}
		out = append(out, o)
	}
	return out
}

const scheduledCols = `id, phone, COALESCE(identificacion,''), COALESCE(nombres,''),
    COALESCE(idcategoria,0), COALESCE(idproducto,0), COALESCE(idcolor,0), COALESCE(cantidad,0),
    COALESCE(idtipopago,0), COALESCE(producto_nombre,''), COALESCE(color_nombre,''),
    COALESCE(latitude,0), COALESCE(longitude,0), hora_propuesta, estado,
    COALESCE(confirm_sent_at,0), created_at`

func (s *sqliteStore) DueScheduled(now int64) []ScheduledOrder {
	rows, err := s.db.Query(`SELECT `+scheduledCols+` FROM scheduled_orders
        WHERE estado = ? AND hora_propuesta <= ? ORDER BY hora_propuesta`, SchedulePendiente, now)
	if err != nil {
		log.Printf("[sqlite] DueScheduled: %v", err)
		return nil
	}
	defer rows.Close()
	return s.scanScheduled(rows)
}

func (s *sqliteStore) GetConfirmingSchedule(phone string) (ScheduledOrder, bool) {
	rows, err := s.db.Query(`SELECT `+scheduledCols+` FROM scheduled_orders
        WHERE phone = ? AND estado = ? ORDER BY id DESC LIMIT 1`, phone, ScheduleConfirmando)
	if err != nil {
		log.Printf("[sqlite] GetConfirmingSchedule %s: %v", phone, err)
		return ScheduledOrder{}, false
	}
	defer rows.Close()
	out := s.scanScheduled(rows)
	if len(out) == 0 {
		return ScheduledOrder{}, false
	}
	return out[0], true
}

func (s *sqliteStore) TieneProgramacionViva(phone string) bool {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM scheduled_orders
        WHERE phone = ? AND estado IN (?, ?)`, phone, SchedulePendiente, ScheduleConfirmando).Scan(&n)
	if err != nil {
		log.Printf("[sqlite] TieneProgramacionViva %s: %v", phone, err)
		return false
	}
	return n > 0
}

func (s *sqliteStore) SetScheduledEstado(id int64, estado string) {
	if _, err := s.db.Exec(`UPDATE scheduled_orders SET estado = ? WHERE id = ?`, estado, id); err != nil {
		log.Printf("[sqlite] SetScheduledEstado %d: %v", id, err)
	}
}

func (s *sqliteStore) MarcarChatLeido(phone string) {
	if _, err := s.db.Exec(`
        INSERT INTO chat_read(phone, read_at) VALUES(?, ?)
        ON CONFLICT(phone) DO UPDATE SET read_at=excluded.read_at`,
		phone, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] MarcarChatLeido %s: %v", phone, err)
	}
}

func (s *sqliteStore) CerrarProgramadoEnEspera(phone string, asignado bool) {
	estado := ScheduleSinRepartidor
	if asignado {
		estado = ScheduleConfirmado
	}
	if _, err := s.db.Exec(
		`UPDATE scheduled_orders SET estado = ? WHERE phone = ? AND estado = ?`,
		estado, phone, ScheduleEnEspera); err != nil {
		log.Printf("[sqlite] CerrarProgramadoEnEspera %s: %v", phone, err)
	}
}

func (s *sqliteStore) MarkConfirmSent(id int64, ts int64) {
	if _, err := s.db.Exec(`UPDATE scheduled_orders SET estado = ?, confirm_sent_at = ? WHERE id = ?`,
		ScheduleConfirmando, ts, id); err != nil {
		log.Printf("[sqlite] MarkConfirmSent %d: %v", id, err)
	}
}

func (s *sqliteStore) ExpireConfirming(olderThan int64) {
	if _, err := s.db.Exec(`UPDATE scheduled_orders SET estado = ? WHERE estado = ? AND confirm_sent_at < ?`,
		ScheduleExpirado, ScheduleConfirmando, olderThan); err != nil {
		log.Printf("[sqlite] ExpireConfirming: %v", err)
	}
}

func (s *sqliteStore) LastClientMessageAt(phone string) (int64, bool) {
	var ts sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(created_at) FROM message_log WHERE phone = ? AND role = 'user'`,
		phone).Scan(&ts)
	if err != nil || !ts.Valid {
		return 0, false
	}
	return ts.Int64, true
}

func (s *sqliteStore) CountScheduled(estado string) int {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM scheduled_orders WHERE estado = ?`, estado).Scan(&n); err != nil {
		log.Printf("[sqlite] CountScheduled: %v", err)
		return 0
	}
	return n
}

func (s *sqliteStore) CreateTicket(phone, motivo, resumen string) int64 {
	res, err := s.db.Exec(
		`INSERT INTO tickets(phone, motivo, resumen, estado, created_at) VALUES(?, ?, ?, ?, ?)`,
		phone, motivo, resumen, TicketAbierto, time.Now().Unix())
	if err != nil {
		log.Printf("[sqlite] CreateTicket %s: %v", phone, err)
		return 0
	}
	id, _ := res.LastInsertId()
	return id
}

func (s *sqliteStore) GetOpenTicket(phone, motivo string) (Ticket, bool) {
	var t Ticket
	err := s.db.QueryRow(`
        SELECT id, phone, motivo, resumen, estado, COALESCE(solucion,''), created_at, COALESCE(closed_at,0)
        FROM tickets WHERE phone = ? AND motivo = ? AND estado = ?
        ORDER BY id DESC LIMIT 1`, phone, motivo, TicketAbierto).
		Scan(&t.ID, &t.Phone, &t.Motivo, &t.Resumen, &t.Estado, &t.Solucion, &t.CreatedAt, &t.ClosedAt)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("[sqlite] GetOpenTicket %s: %v", phone, err)
		}
		return Ticket{}, false
	}
	return t, true
}

func (s *sqliteStore) ListTickets(estado string, limit int) []Ticket {
	if limit <= 0 {
		limit = 200
	}
	q := `SELECT id, phone, COALESCE(motivo,''), COALESCE(resumen,''), estado, COALESCE(solucion,''),
                 created_at, COALESCE(closed_at,0) FROM tickets`
	args := []any{}
	if estado == TicketAbierto || estado == TicketCerrado {
		q += ` WHERE estado = ?`
		args = append(args, estado)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		log.Printf("[sqlite] ListTickets: %v", err)
		return nil
	}
	defer rows.Close()
	var out []Ticket
	for rows.Next() {
		var t Ticket
		if err := rows.Scan(&t.ID, &t.Phone, &t.Motivo, &t.Resumen, &t.Estado, &t.Solucion,
			&t.CreatedAt, &t.ClosedAt); err != nil {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (s *sqliteStore) CloseTicket(id int64, solucion string) bool {
	// SIN SOLUCIÓN NO SE CIERRA. Un ticket cerrado en blanco borra la única pista de qué se hizo, y
	// lo que se aprende de un fallo está justamente ahí. El 26/09 la tabla tenía 55 tickets: 53
	// abiertos y 2 cerrados, los dos sin nada escrito, así que de esos dos no quedó nada.
	// Ver specs/tickets-que-nadie-cierra.md.
	if strings.TrimSpace(solucion) == "" {
		log.Printf("[sqlite] CloseTicket %d rechazado: hay que escribir qué se hizo", id)
		return false
	}
	res, err := s.db.Exec(
		`UPDATE tickets SET estado = ?, solucion = ?, closed_at = ? WHERE id = ? AND estado = ?`,
		TicketCerrado, solucion, time.Now().Unix(), id, TicketAbierto)
	if err != nil {
		log.Printf("[sqlite] CloseTicket %d: %v", id, err)
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (s *sqliteStore) GetChatMode(phone string) string {
	var mode string
	err := s.db.QueryRow(`SELECT mode FROM chat_control WHERE phone = ?`, phone).Scan(&mode)
	if err != nil || mode == "" {
		return ChatModeBot
	}
	return mode
}

func (s *sqliteStore) SetChatMode(phone, mode string) {
	if mode != ChatModeHuman {
		mode = ChatModeBot
	}
	if _, err := s.db.Exec(`
        INSERT INTO chat_control(phone, mode, updated_at) VALUES(?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET mode=excluded.mode, updated_at=excluded.updated_at`,
		phone, mode, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetChatMode %s: %v", phone, err)
	}
}

func (s *sqliteStore) SetAgenteHasta(phone string, hasta int64) {
	if _, err := s.db.Exec(`
        INSERT INTO agente_chat(phone, hasta) VALUES(?, ?)
        ON CONFLICT(phone) DO UPDATE SET hasta=excluded.hasta`, phone, hasta); err != nil {
		log.Printf("[sqlite] SetAgenteHasta %s: %v", phone, err)
	}
}

func (s *sqliteStore) AgenteHasta(phone string) int64 {
	var hasta int64
	if err := s.db.QueryRow(`SELECT hasta FROM agente_chat WHERE phone = ?`, phone).Scan(&hasta); err != nil {
		return 0
	}
	return hasta
}

func (s *sqliteStore) History(phone string) []*genai.Content {
	minTime := time.Now().Add(-convTTL).Unix()
	// Últimos maxTurns turnos dentro del TTL, devueltos en orden cronológico.
	rows, err := s.db.Query(`
        SELECT role, content FROM (
            SELECT id, role, content FROM turns
            WHERE phone = ? AND created_at >= ?
            ORDER BY id DESC LIMIT ?
        ) ORDER BY id ASC`, phone, minTime, maxTurns)
	if err != nil {
		log.Printf("[sqlite] History %s: %v", phone, err)
		return nil
	}
	defer rows.Close()

	var out []*genai.Content
	for rows.Next() {
		var role, content string
		if err := rows.Scan(&role, &content); err != nil {
			log.Printf("[sqlite] scan turno: %v", err)
			continue
		}
		out = append(out, turn{Role: role, Text: content}.toContent())
	}
	return out
}

func (s *sqliteStore) appendTurn(phone, role, text string) {
	now := time.Now().Unix()
	if _, err := s.db.Exec(
		`INSERT INTO turns(phone, role, content, created_at) VALUES(?, ?, ?, ?)`,
		phone, role, text, now); err != nil {
		log.Printf("[sqlite] insert turno %s: %v", phone, err)
		return
	}
	// Limpieza perezosa: borra turnos vencidos y los que exceden maxTurns para este cliente.
	minTime := time.Now().Add(-convTTL).Unix()
	if _, err := s.db.Exec(`
        DELETE FROM turns
        WHERE phone = ? AND (
            created_at < ?
            OR id NOT IN (SELECT id FROM turns WHERE phone = ? ORDER BY id DESC LIMIT ?)
        )`, phone, minTime, phone, maxTurns); err != nil {
		log.Printf("[sqlite] limpieza turnos %s: %v", phone, err)
	}
}

func (s *sqliteStore) ClearHistory(phone string) {
	if _, err := s.db.Exec(`DELETE FROM turns WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearHistory %s: %v", phone, err)
	}
}

func (s *sqliteStore) AppendUser(phone, text string)  { s.appendTurn(phone, "user", text) }
func (s *sqliteStore) AppendModel(phone, text string) { s.appendTurn(phone, "model", text) }

func (s *sqliteStore) ClearLocation(phone string) {
	if _, err := s.db.Exec(`DELETE FROM locations WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearLocation %s: %v", phone, err)
	}
	if _, err := s.db.Exec(`DELETE FROM location_labels WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearLocation etiqueta %s: %v", phone, err)
	}
}

func (s *sqliteStore) SetDireccionTexto(phone, direccion string) {
	if strings.TrimSpace(direccion) == "" {
		return
	}
	if _, err := s.db.Exec(`
        INSERT INTO location_labels(phone, direccion, updated_at) VALUES(?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET direccion=excluded.direccion, updated_at=excluded.updated_at`,
		phone, direccion, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetDireccionTexto %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetDireccionTexto(phone string) (string, bool) {
	var d string
	if err := s.db.QueryRow(`SELECT direccion FROM location_labels WHERE phone = ?`,
		phone).Scan(&d); err != nil {
		return "", false
	}
	return d, strings.TrimSpace(d) != ""
}

func (s *sqliteStore) SetPedidoEsperandoDireccion(phone string, items []ItemPedido) {
	// La primera línea va en las columnas clásicas (compat con filas viejas y con el panel);
	// el pedido COMPLETO viaja en items como JSON. Con una sola línea, items queda vacío y la
	// fila es idéntica a las de siempre.
	var color string
	var cantidad int
	if len(items) > 0 {
		color, cantidad = items[0].Color, items[0].Cantidad
	}
	extra := ""
	if len(items) > 1 {
		extra = itemsAJSON(items)
	}
	if _, err := s.db.Exec(`
        INSERT INTO pending_address(phone, color, cantidad, items, created_at) VALUES(?, ?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET color=excluded.color, cantidad=excluded.cantidad,
            items=excluded.items, created_at=excluded.created_at`,
		phone, color, cantidad, extra, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetPedidoEsperandoDireccion %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetPedidoEsperandoDireccion(phone string) ([]ItemPedido, bool) {
	var color string
	var cantidad int
	var extra string
	if err := s.db.QueryRow(`SELECT color, cantidad, COALESCE(items,'') FROM pending_address WHERE phone = ?`,
		phone).Scan(&color, &cantidad, &extra); err != nil {
		return nil, false
	}
	if items := itemsDeJSON(extra); len(items) > 0 {
		return items, true
	}
	return []ItemPedido{{Color: color, Cantidad: cantidad}}, true
}

func (s *sqliteStore) ClearPedidoEsperandoDireccion(phone string) {
	if _, err := s.db.Exec(`DELETE FROM pending_address WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearPedidoEsperandoDireccion %s: %v", phone, err)
	}
}

func (s *sqliteStore) SetLocation(phone string, lat, lng float64) {
	if _, err := s.db.Exec(`
        INSERT INTO locations(phone, latitude, longitude, updated_at) VALUES(?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET latitude=excluded.latitude,
            longitude=excluded.longitude, updated_at=excluded.updated_at`,
		phone, lat, lng, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetLocation %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetLocation(phone string) (Location, bool) {
	minTime := time.Now().Add(-convTTL).Unix()
	var loc Location
	err := s.db.QueryRow(
		`SELECT latitude, longitude, updated_at FROM locations WHERE phone = ? AND updated_at >= ?`,
		phone, minTime).Scan(&loc.Latitude, &loc.Longitude, &loc.UpdatedAt)
	if err == sql.ErrNoRows {
		return Location{}, false
	}
	if err != nil {
		log.Printf("[sqlite] GetLocation %s: %v", phone, err)
		return Location{}, false
	}
	return loc, true
}

func (s *sqliteStore) SetAccount(phone string, account Account) {
	if _, err := s.db.Exec(`
        INSERT INTO accounts(phone, username, password, user_id, jwt, refresh, created_at)
        VALUES(?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            username=excluded.username,
            password=excluded.password,
            user_id=excluded.user_id,
            jwt=excluded.jwt,
            refresh=excluded.refresh`,
		phone, account.Username, account.Password, account.UserID, account.JWT, account.Refresh, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetAccount %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetAccount(phone string) (Account, bool) {
	var account Account
	err := s.db.QueryRow(
		`SELECT username, password, user_id, jwt, refresh FROM accounts WHERE phone = ?`, phone).
		Scan(&account.Username, &account.Password, &account.UserID, &account.JWT, &account.Refresh)
	if err == sql.ErrNoRows {
		return Account{}, false
	}
	if err != nil {
		log.Printf("[sqlite] GetAccount %s: %v", phone, err)
		return Account{}, false
	}
	return account, true
}

func (s *sqliteStore) SetProfile(phone string, profile Profile) {
	if _, err := s.db.Exec(`
        INSERT INTO profiles(phone, identificacion, nombres, correo, perfil_whatsapp, updated_at)
        VALUES(?, ?, ?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            identificacion=excluded.identificacion,
            nombres=excluded.nombres,
            correo=excluded.correo,
            perfil_whatsapp=excluded.perfil_whatsapp,
            updated_at=excluded.updated_at`,
		phone, profile.Identificacion, profile.Nombres, profile.Correo,
		profile.PerfilWhatsApp, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetProfile %s: %v", phone, err)
	}
}

func (s *sqliteStore) SetPerfilWhatsApp(phone, nombre string) {
	// UPSERT: el cliente puede escribir por primera vez sin tener aún cédula ni nombre legal,
	// y aun así queremos guardar cómo se llama en WhatsApp.
	if _, err := s.db.Exec(`
        INSERT INTO profiles(phone, identificacion, nombres, correo, perfil_whatsapp, updated_at)
        VALUES(?, '', '', '', ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            perfil_whatsapp=excluded.perfil_whatsapp,
            updated_at=excluded.updated_at`,
		phone, nombre, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetPerfilWhatsApp %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetProfile(phone string) (Profile, bool) {
	var profile Profile
	err := s.db.QueryRow(
		`SELECT identificacion, nombres, correo, COALESCE(perfil_whatsapp,'')
         FROM profiles WHERE phone = ?`, phone).
		Scan(&profile.Identificacion, &profile.Nombres, &profile.Correo, &profile.PerfilWhatsApp)
	if err == sql.ErrNoRows {
		return Profile{}, false
	}
	return profile, true
}

func (s *sqliteStore) SetLastOrder(phone string, order LastOrder) {
	if _, err := s.db.Exec(`
        INSERT INTO last_orders(phone, producto, color, cantidad, fecha,
                                latitude, longitude, alias, direccion, items, updated_at)
        VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            producto=excluded.producto,
            color=excluded.color,
            cantidad=excluded.cantidad,
            fecha=excluded.fecha,
            latitude=excluded.latitude,
            longitude=excluded.longitude,
            alias=excluded.alias,
            direccion=excluded.direccion,
            items=excluded.items,
            updated_at=excluded.updated_at`,
		phone, order.Producto, order.Color, order.Cantidad, order.Fecha,
		order.Latitude, order.Longitude, order.Alias, order.Direccion,
		itemsAJSON(order.Items), time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetLastOrder %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetLastOrder(phone string) (LastOrder, bool) {
	var order LastOrder
	var items string
	err := s.db.QueryRow(
		`SELECT producto, color, cantidad, fecha, latitude, longitude, alias, direccion,
                COALESCE(items,'')
         FROM last_orders WHERE phone = ?`, phone).
		Scan(&order.Producto, &order.Color, &order.Cantidad, &order.Fecha,
			&order.Latitude, &order.Longitude, &order.Alias, &order.Direccion, &items)
	if err == sql.ErrNoRows {
		return LastOrder{}, false
	}
	if err != nil {
		log.Printf("[sqlite] GetLastOrder %s: %v", phone, err)
		return LastOrder{}, false
	}
	order.Items = itemsDeJSON(items)
	return order, true
}

// itemsAJSON / itemsDeJSON serializan las líneas multicolor para SQLite. Vacío <-> "" para que
// los pedidos de un solo color no arrastren un "[]" que nadie necesita, y para que las filas
// anteriores a C1 (items = ”) se lean como lo que son: sin lista.
func itemsAJSON(items []ItemPedido) string {
	if len(items) == 0 {
		return ""
	}
	b, err := json.Marshal(items)
	if err != nil {
		log.Printf("[sqlite] serializando items: %v", err)
		return ""
	}
	return string(b)
}

func itemsDeJSON(s string) []ItemPedido {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var items []ItemPedido
	if err := json.Unmarshal([]byte(s), &items); err != nil {
		log.Printf("[sqlite] leyendo items: %v", err)
		return nil
	}
	return items
}

func (s *sqliteStore) LastActivity(phone string) (time.Time, bool) {
	var unix int64
	err := s.db.QueryRow(`SELECT last_at FROM activity WHERE phone = ?`, phone).Scan(&unix)
	if err == sql.ErrNoRows {
		return time.Time{}, false
	}
	if err != nil {
		log.Printf("[sqlite] LastActivity %s: %v", phone, err)
		return time.Time{}, false
	}
	return time.Unix(unix, 0), true
}

func (s *sqliteStore) TouchActivity(phone string) {
	if _, err := s.db.Exec(`
        INSERT INTO activity(phone, last_at) VALUES(?, ?)
        ON CONFLICT(phone) DO UPDATE SET last_at=excluded.last_at`,
		phone, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] TouchActivity %s: %v", phone, err)
	}
}

func (s *sqliteStore) SetOrderDraft(phone string, draft OrderDraft) {
	if _, err := s.db.Exec(`
        INSERT INTO order_drafts(phone, color, cantidad, updated_at) VALUES(?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            color=excluded.color, cantidad=excluded.cantidad, updated_at=excluded.updated_at`,
		phone, draft.Color, draft.Cantidad, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetOrderDraft %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetOrderDraft(phone string) (OrderDraft, bool) {
	var draft OrderDraft
	err := s.db.QueryRow(
		`SELECT color, cantidad FROM order_drafts WHERE phone = ?`, phone).
		Scan(&draft.Color, &draft.Cantidad)
	if err == sql.ErrNoRows {
		return OrderDraft{}, false
	}
	if err != nil {
		log.Printf("[sqlite] GetOrderDraft %s: %v", phone, err)
		return OrderDraft{}, false
	}
	return draft, true
}

func (s *sqliteStore) ClearOrderDraft(phone string) {
	if _, err := s.db.Exec(`DELETE FROM order_drafts WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearOrderDraft %s: %v", phone, err)
	}
}

func (s *sqliteStore) SetPendingVerification(phone string, account Account) {
	if _, err := s.db.Exec(`
        INSERT INTO pending_verif(phone, username, password, user_id, jwt, refresh, created_at)
        VALUES(?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            username=excluded.username,
            password=excluded.password,
            user_id=excluded.user_id,
            jwt=excluded.jwt,
            refresh=excluded.refresh`,
		phone, account.Username, account.Password, account.UserID, account.JWT, account.Refresh, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetPendingVerification %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetPendingVerification(phone string) (Account, bool) {
	var account Account
	err := s.db.QueryRow(
		`SELECT username, password, user_id, jwt, refresh FROM pending_verif WHERE phone = ?`, phone).
		Scan(&account.Username, &account.Password, &account.UserID, &account.JWT, &account.Refresh)
	if err == sql.ErrNoRows {
		return Account{}, false
	}
	if err != nil {
		log.Printf("[sqlite] GetPendingVerification %s: %v", phone, err)
		return Account{}, false
	}
	return account, true
}

// La oferta de cambio de color vive MINUTOS (hasta que el cliente toca un botón), así que
// no amerita tabla: en el store sqlite se guarda en memoria, igual de válido para el proceso
// único del bot. Si el bot se reinicia con una oferta pendiente, el cliente responde, el
// interceptor no encuentra el slot y el mensaje sigue al modelo: degradación aceptable.
var colorSwapMem sync.Map // phone -> PendingColorSwap

func (s *sqliteStore) SetPendingColorSwap(phone string, sw PendingColorSwap) {
	colorSwapMem.Store(phone, sw)
}

func (s *sqliteStore) GetPendingColorSwap(phone string) (PendingColorSwap, bool) {
	v, ok := colorSwapMem.Load(phone)
	if !ok {
		return PendingColorSwap{}, false
	}
	return v.(PendingColorSwap), true
}

func (s *sqliteStore) ClearPendingColorSwap(phone string) {
	colorSwapMem.Delete(phone)
}

// guardarUbicMem: la oferta de nombrar la ubicación vive en memoria como la de cambio de color.
// Es de un solo turno -se pregunta y se responde en el momento-, así que no merece una tabla; y
// si el bot se reinicia entremedias, lo peor que pasa es que no se guarde el nombre y se le
// vuelva a ofrecer en el pedido siguiente.
var guardarUbicMem sync.Map // phone -> PendingGuardarUbicacion

func (s *sqliteStore) SetPendingGuardarUbicacion(phone string, p PendingGuardarUbicacion) {
	guardarUbicMem.Store(phone, p)
}

func (s *sqliteStore) GetPendingGuardarUbicacion(phone string) (PendingGuardarUbicacion, bool) {
	v, ok := guardarUbicMem.Load(phone)
	if !ok {
		return PendingGuardarUbicacion{}, false
	}
	return v.(PendingGuardarUbicacion), true
}

// --- Consentimiento de protección de datos (durable; specs/consentimiento-proteccion-datos.md) ---

func (s *sqliteStore) SetConsentimiento(phone string, c Consentimiento) {
	if c.Fecha.IsZero() {
		c.Fecha = time.Now()
	}
	acepta, sincronizado := 0, 0
	if c.Acepta {
		acepta = 1
	}
	if c.Sincronizado {
		sincronizado = 1
	}
	if _, err := s.db.Exec(`
        INSERT INTO consentimiento_pdp(phone, acepta, fecha, sincronizado)
        VALUES(?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            acepta=excluded.acepta,
            fecha=excluded.fecha,
            sincronizado=excluded.sincronizado`,
		phone, acepta, c.Fecha.Unix(), sincronizado); err != nil {
		log.Printf("[sqlite] SetConsentimiento %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetConsentimiento(phone string) (Consentimiento, bool) {
	var acepta, fecha, sincronizado int64
	err := s.db.QueryRow(
		`SELECT acepta, fecha, sincronizado FROM consentimiento_pdp WHERE phone = ?`,
		phone).Scan(&acepta, &fecha, &sincronizado)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("[sqlite] GetConsentimiento %s: %v", phone, err)
		}
		// Ante un error de lectura se devuelve "no ha respondido", que hace que se le pregunte
		// otra vez. Es la única falla segura: preguntar de más molesta, pero dar por consentido
		// a quien no lo está —o por negado a quien sí aceptó— es el error que no se puede cometer.
		return Consentimiento{}, false
	}
	return Consentimiento{
		Acepta:       acepta == 1,
		Fecha:        time.Unix(fecha, 0),
		Sincronizado: sincronizado == 1,
	}, true
}

func (s *sqliteStore) SetConsentimientoPendiente(phone string) {
	if _, err := s.db.Exec(`
        INSERT INTO consentimiento_pendiente(phone, created_at) VALUES(?, ?)
        ON CONFLICT(phone) DO UPDATE SET created_at=excluded.created_at`,
		phone, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetConsentimientoPendiente %s: %v", phone, err)
	}
}

func (s *sqliteStore) ConsentimientoPendiente(phone string) bool {
	var creado int64
	err := s.db.QueryRow(
		`SELECT created_at FROM consentimiento_pendiente WHERE phone = ?`, phone).Scan(&creado)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("[sqlite] ConsentimientoPendiente %s: %v", phone, err)
		}
		return false
	}
	// CADUCIDAD: una espera vieja no puede bloquear al cliente para siempre. Ver VidaEsperaPDP.
	if time.Since(time.Unix(creado, 0)) > VidaEsperaPDP {
		log.Printf("[consentimiento] %s: la espera del menú caducó; se le preguntará de nuevo", phone)
		s.ClearConsentimientoPendiente(phone)
		return false
	}
	return true
}

func (s *sqliteStore) ClearConsentimientoPendiente(phone string) {
	if _, err := s.db.Exec(
		`DELETE FROM consentimiento_pendiente WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearConsentimientoPendiente %s: %v", phone, err)
	}
}

// --- Tarjeta de estado en Telegram ---

func (s *sqliteStore) GetTarjetaEstado(phone string) (TarjetaEstado, bool) {
	var t TarjetaEstado
	err := s.db.QueryRow(
		`SELECT message_id, thread_id, etapa, detalle, pedido_id, error
           FROM tarjeta_estado WHERE phone = ?`, phone).
		Scan(&t.MessageID, &t.ThreadID, &t.Etapa, &t.Detalle, &t.PedidoID, &t.Error)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("[sqlite] GetTarjetaEstado %s: %v", phone, err)
		}
		return TarjetaEstado{}, false
	}
	return t, true
}

func (s *sqliteStore) SetTarjetaEstado(phone string, t TarjetaEstado) {
	if _, err := s.db.Exec(`
        INSERT INTO tarjeta_estado(phone, message_id, thread_id, etapa, detalle, pedido_id, error, updated_at)
        VALUES(?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            message_id=excluded.message_id,
            thread_id=excluded.thread_id,
            etapa=excluded.etapa,
            detalle=excluded.detalle,
            pedido_id=excluded.pedido_id,
            error=excluded.error,
            updated_at=excluded.updated_at`,
		phone, t.MessageID, t.ThreadID, t.Etapa, t.Detalle, t.PedidoID, t.Error,
		time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetTarjetaEstado %s: %v", phone, err)
	}
}

func (s *sqliteStore) ClearTarjetaEstado(phone string) {
	if _, err := s.db.Exec(`DELETE FROM tarjeta_estado WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearTarjetaEstado %s: %v", phone, err)
	}
}

// --- Invitación a la app ---

func (s *sqliteStore) MarcarInvitacionApp(phone string, cuando time.Time) {
	if _, err := s.db.Exec(`
        INSERT INTO invitacion_app(phone, enviada_en) VALUES(?, ?)
        ON CONFLICT(phone) DO UPDATE SET enviada_en=excluded.enviada_en`,
		phone, cuando.Unix()); err != nil {
		log.Printf("[sqlite] MarcarInvitacionApp %s: %v", phone, err)
	}
}

func (s *sqliteStore) UltimaInvitacionApp(phone string) (time.Time, bool) {
	var unix int64
	err := s.db.QueryRow(`SELECT enviada_en FROM invitacion_app WHERE phone = ?`, phone).Scan(&unix)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("[sqlite] UltimaInvitacionApp %s: %v", phone, err)
		}
		return time.Time{}, false
	}
	return time.Unix(unix, 0), true
}

// --- Menú de horas para programar ---
//
// Durable: entre que se le manda el menú y el cliente toca una hora puede pasar rato (o un
// reinicio del bot). Si se perdiera, su elección se iría al modelo en vez de resolverse aquí.

func (s *sqliteStore) SetEligiendoHora(phone string) {
	if _, err := s.db.Exec(`
        INSERT INTO eligiendo_hora(phone, created_at) VALUES(?, ?)
        ON CONFLICT(phone) DO UPDATE SET created_at=excluded.created_at`,
		phone, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetEligiendoHora %s: %v", phone, err)
	}
}

func (s *sqliteStore) EligiendoHora(phone string) bool {
	var uno int
	err := s.db.QueryRow(`SELECT 1 FROM eligiendo_hora WHERE phone = ?`, phone).Scan(&uno)
	if err != nil && err != sql.ErrNoRows {
		log.Printf("[sqlite] EligiendoHora %s: %v", phone, err)
	}
	return err == nil
}

func (s *sqliteStore) ClearEligiendoHora(phone string) {
	if _, err := s.db.Exec(`DELETE FROM eligiendo_hora WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearEligiendoHora %s: %v", phone, err)
	}
}

func (s *sqliteStore) ClearPendingGuardarUbicacion(phone string) {
	guardarUbicMem.Delete(phone)
}

// --- Pedido en curso (ficha de lo que el cliente va eligiendo) ---

func (s *sqliteStore) SetPedidoEnCurso(phone string, p PedidoEnCurso) {
	if _, err := s.db.Exec(`
        INSERT INTO pedido_en_curso(phone, color, cantidad, hora, flujo, items, updated_at) VALUES(?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            color=excluded.color, cantidad=excluded.cantidad, hora=excluded.hora,
            flujo=excluded.flujo, items=excluded.items, updated_at=excluded.updated_at`,
		phone, p.Color, p.Cantidad, p.Hora, p.Flujo, itemsAJSON(p.Items), time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetPedidoEnCurso %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetPedidoEnCurso(phone string) (PedidoEnCurso, bool) {
	// Purga perezosa: una ficha más vieja que la sesión ya no representa nada.
	minTime := time.Now().Add(-SessionGap).Unix()
	if _, err := s.db.Exec(`DELETE FROM pedido_en_curso WHERE updated_at < ?`, minTime); err != nil {
		log.Printf("[sqlite] purga pedido_en_curso: %v", err)
	}
	var p PedidoEnCurso
	var items string
	var updated int64
	err := s.db.QueryRow(`SELECT color, cantidad, hora, flujo, COALESCE(items,''), updated_at FROM pedido_en_curso WHERE phone = ?`, phone).
		Scan(&p.Color, &p.Cantidad, &p.Hora, &p.Flujo, &items, &updated)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("[sqlite] GetPedidoEnCurso %s: %v", phone, err)
		}
		return PedidoEnCurso{}, false
	}
	p.Items = itemsDeJSON(items)
	p.UpdatedAt = time.Unix(updated, 0)
	return p, true
}

func (s *sqliteStore) ClearPedidoEnCurso(phone string) {
	if _, err := s.db.Exec(`DELETE FROM pedido_en_curso WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearPedidoEnCurso %s: %v", phone, err)
	}
}

func (s *sqliteStore) SetPendingRating(phone string, rating PendingRating) {
	if _, err := s.db.Exec(`
        INSERT INTO pending_rating(phone, pedido_id, conductor, created_at) VALUES(?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            pedido_id=excluded.pedido_id, conductor=excluded.conductor, created_at=excluded.created_at`,
		phone, rating.PedidoID, rating.Conductor, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetPendingRating %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetPendingRating(phone string) (PendingRating, bool) {
	// Caducidad (RatingTTL): un pendiente viejo se ignora (y se purga perezosamente) para que
	// el bot no pida la calificación en cada conversación por los siglos de los siglos.
	minTime := time.Now().Add(-RatingTTL).Unix()
	if _, err := s.db.Exec(`DELETE FROM pending_rating WHERE created_at < ?`, minTime); err != nil {
		log.Printf("[sqlite] purga pending_rating: %v", err)
	}
	var rating PendingRating
	err := s.db.QueryRow(
		`SELECT pedido_id, conductor FROM pending_rating WHERE phone = ? AND created_at >= ?`,
		phone, minTime).
		Scan(&rating.PedidoID, &rating.Conductor)
	if err == sql.ErrNoRows {
		return PendingRating{}, false
	}
	if err != nil {
		log.Printf("[sqlite] GetPendingRating %s: %v", phone, err)
		return PendingRating{}, false
	}
	return rating, true
}

func (s *sqliteStore) ClearPendingRating(phone string) {
	if _, err := s.db.Exec(`DELETE FROM pending_rating WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearPendingRating %s: %v", phone, err)
	}
}

// deliveryCheckTTL: un chequeo de entrega no vive más de un día. Si el cliente nunca respondió a la
// pregunta, no tiene sentido perseguirlo indefinidamente (igual que la calificación).
const deliveryCheckTTL = 24 * time.Hour

func (s *sqliteStore) SetPendingDeliveryCheck(phone string, chk PendingDeliveryCheck) {
	preguntado, esperaYaLlego := 0, 0
	if chk.Preguntado {
		preguntado = 1
	}
	if chk.EsperaYaLlego {
		esperaYaLlego = 1
	}
	if _, err := s.db.Exec(`
        INSERT INTO pending_delivery(phone, pedido_id, conductor, modo_datos, preguntar_en, preguntado, espera_ya_llego, created_at)
        VALUES(?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET
            pedido_id=excluded.pedido_id, conductor=excluded.conductor, modo_datos=excluded.modo_datos,
            preguntar_en=excluded.preguntar_en, preguntado=excluded.preguntado,
            espera_ya_llego=excluded.espera_ya_llego`,
		phone, chk.PedidoID, chk.Conductor, chk.ModoDatos, chk.PreguntarEn, preguntado,
		esperaYaLlego, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetPendingDeliveryCheck %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetPendingDeliveryCheck(phone string) (PendingDeliveryCheck, bool) {
	minTime := time.Now().Add(-deliveryCheckTTL).Unix()
	if _, err := s.db.Exec(`DELETE FROM pending_delivery WHERE created_at < ?`, minTime); err != nil {
		log.Printf("[sqlite] purga pending_delivery: %v", err)
	}
	var chk PendingDeliveryCheck
	var preguntado, esperaYaLlego int
	err := s.db.QueryRow(
		`SELECT pedido_id, conductor, modo_datos, preguntar_en, preguntado, espera_ya_llego
         FROM pending_delivery WHERE phone = ? AND created_at >= ?`, phone, minTime).
		Scan(&chk.PedidoID, &chk.Conductor, &chk.ModoDatos, &chk.PreguntarEn, &preguntado, &esperaYaLlego)
	if err == sql.ErrNoRows {
		return PendingDeliveryCheck{}, false
	}
	if err != nil {
		log.Printf("[sqlite] GetPendingDeliveryCheck %s: %v", phone, err)
		return PendingDeliveryCheck{}, false
	}
	chk.Preguntado = preguntado != 0
	chk.EsperaYaLlego = esperaYaLlego != 0
	return chk, true
}

func (s *sqliteStore) ClearPendingDeliveryCheck(phone string) {
	if _, err := s.db.Exec(`DELETE FROM pending_delivery WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearPendingDeliveryCheck %s: %v", phone, err)
	}
}

func (s *sqliteStore) PendingDeliveryChecks() map[string]PendingDeliveryCheck {
	out := make(map[string]PendingDeliveryCheck)
	minTime := time.Now().Add(-deliveryCheckTTL).Unix()
	rows, err := s.db.Query(
		`SELECT phone, pedido_id, conductor, modo_datos, preguntar_en, preguntado
         FROM pending_delivery WHERE created_at >= ?`, minTime)
	if err != nil {
		log.Printf("[sqlite] PendingDeliveryChecks: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var phone string
		var chk PendingDeliveryCheck
		var preguntado int
		if err := rows.Scan(&phone, &chk.PedidoID, &chk.Conductor, &chk.ModoDatos,
			&chk.PreguntarEn, &preguntado); err != nil {
			log.Printf("[sqlite] PendingDeliveryChecks scan: %v", err)
			continue
		}
		chk.Preguntado = preguntado != 0
		out[phone] = chk
	}
	return out
}

func (s *sqliteStore) SetOrderPhone(pedidoID int, phone string) {
	if _, err := s.db.Exec(`
        INSERT INTO order_phone(pedido_id, phone, created_at) VALUES(?, ?, ?)
        ON CONFLICT(pedido_id) DO UPDATE SET phone=excluded.phone, created_at=excluded.created_at`,
		pedidoID, phone, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetOrderPhone %d: %v", pedidoID, err)
	}
}

func (s *sqliteStore) GetOrderPhone(pedidoID int) (string, bool) {
	var phone string
	err := s.db.QueryRow(`SELECT phone FROM order_phone WHERE pedido_id = ?`, pedidoID).Scan(&phone)
	if err == sql.ErrNoRows {
		return "", false
	}
	if err != nil {
		log.Printf("[sqlite] GetOrderPhone %d: %v", pedidoID, err)
		return "", false
	}
	return phone, true
}

func (s *sqliteStore) SetActivePedido(phone string, pedidoID int) {
	// Pedido NUEVO: el enlace del anterior se borra en el mismo UPSERT (seguimiento=''). Si no,
	// un camino que marca el pedido sin guardar enlace —la espera de conductor, que asigna
	// minutos después— dejaría vigente el enlace del pedido viejo.
	if _, err := s.db.Exec(`
        INSERT INTO active_pedido(phone, pedido_id, created_at, seguimiento) VALUES(?, ?, ?, '')
        ON CONFLICT(phone) DO UPDATE SET pedido_id=excluded.pedido_id, created_at=excluded.created_at,
            seguimiento=CASE WHEN active_pedido.pedido_id = excluded.pedido_id THEN active_pedido.seguimiento ELSE '' END`,
		phone, pedidoID, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetActivePedido %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetActivePedido(phone string) (int, bool) {
	var id int
	err := s.db.QueryRow(`SELECT pedido_id FROM active_pedido WHERE phone = ?`, phone).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, false
	}
	if err != nil {
		log.Printf("[sqlite] GetActivePedido %s: %v", phone, err)
		return 0, false
	}
	return id, true
}

// El rechazo de cobertura VERIFICADO por coordenadas vive en memoria, como las otras marcas de
// un solo turno (la oferta de color, la de guardar ubicación): dura lo que la conversación y si
// el bot reinicia, lo peor que pasa es que se le vuelva a pedir la ubicación al cliente.
var fueraCoberturaMem sync.Map // phone -> true

func (s *sqliteStore) MarcarFueraDeCobertura(phone string) {
	fueraCoberturaMem.Store(phone, true)
}

func (s *sqliteStore) FueraDeCoberturaVerificado(phone string) bool {
	_, ok := fueraCoberturaMem.Load(phone)
	return ok
}

func (s *sqliteStore) LimpiarFueraDeCobertura(phone string) {
	fueraCoberturaMem.Delete(phone)
}

// El sector cubierto vive en memoria por lo mismo que el rechazo: dura la conversación y solo se
// usa para confirmarle al cliente que llegamos a su zona. Si el bot reinicia, el peor caso es que
// no se le nombre el sector; el pedido sigue igual porque la geocerca se consulta aparte.
var sectorCubiertoMem sync.Map // phone -> sector

func (s *sqliteStore) SetSectorCubierto(phone, sector string) {
	sectorCubiertoMem.Store(phone, sector)
}

func (s *sqliteStore) SectorCubierto(phone string) string {
	if v, ok := sectorCubiertoMem.Load(phone); ok {
		if sector, ok := v.(string); ok {
			return sector
		}
	}
	return ""
}

func (s *sqliteStore) LimpiarSectorCubierto(phone string) {
	sectorCubiertoMem.Delete(phone)
}

// La bienvenida pendiente y la marca de "ya se presentó" viven EN MEMORIA, como el sector
// cubierto: duran un solo turno (se ponen y se consumen en el mismo mensaje entrante). Si el
// proceso se reinicia justo en medio, lo que se pierde es un saludo, no un pedido — y al siguiente
// mensaje el cliente ya está "a media conversación", así que tampoco le correspondería.
var (
	bienvenidaPendMem sync.Map // phone -> texto de la presentación por entregar
	yaSePresentoMem   sync.Map // phone -> el código se presentó en este turno
)

func (s *sqliteStore) SetBienvenidaPendiente(phone, texto string) {
	bienvenidaPendMem.Store(phone, texto)
}

func (s *sqliteStore) BienvenidaPendiente(phone string) string {
	if v, ok := bienvenidaPendMem.Load(phone); ok {
		if texto, ok := v.(string); ok {
			return texto
		}
	}
	return ""
}

func (s *sqliteStore) LimpiarBienvenidaPendiente(phone string) {
	bienvenidaPendMem.Delete(phone)
}

func (s *sqliteStore) MarcarYaSePresento(phone string) {
	yaSePresentoMem.Store(phone, true)
}

func (s *sqliteStore) YaSePresento(phone string) bool {
	v, ok := yaSePresentoMem.Load(phone)
	if !ok {
		return false
	}
	b, _ := v.(bool)
	return b
}

func (s *sqliteStore) LimpiarYaSePresento(phone string) {
	yaSePresentoMem.Delete(phone)
}

// El enlace de seguimiento vive junto al pedido activo (misma fila): así no hay forma de que
// sobreviva a su pedido. Se guarda en la tabla existente por la columna `seguimiento`, que
// entra por el ALTER idempotente.
func (s *sqliteStore) SetSeguimientoActivo(phone, url string) {
	if _, err := s.db.Exec(`UPDATE active_pedido SET seguimiento = ? WHERE phone = ?`, url, phone); err != nil {
		log.Printf("[sqlite] SetSeguimientoActivo %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetSeguimientoActivo(phone string) string {
	var url string
	// Sin fila en active_pedido (cancelado/entregado) no hay enlace: el DELETE se lo llevó.
	if err := s.db.QueryRow(`SELECT COALESCE(seguimiento,'') FROM active_pedido WHERE phone = ?`, phone).Scan(&url); err != nil {
		return ""
	}
	return url
}

func (s *sqliteStore) ActivePedidoDesde(phone string) time.Duration {
	var creado int64
	if err := s.db.QueryRow(`SELECT created_at FROM active_pedido WHERE phone = ?`, phone).Scan(&creado); err != nil {
		return 0
	}
	return time.Since(time.Unix(creado, 0))
}

func (s *sqliteStore) ClearActivePedido(phone string) {
	if _, err := s.db.Exec(`DELETE FROM active_pedido WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearActivePedido %s: %v", phone, err)
	}
}

func (s *sqliteStore) SetPendingWait(phone string, w PendingWait) {
	data, err := json.Marshal(w)
	if err != nil {
		log.Printf("[sqlite] SetPendingWait marshal %s: %v", phone, err)
		return
	}
	if _, err := s.db.Exec(`
        INSERT INTO pending_wait(phone, data, created_at) VALUES(?, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET data=excluded.data, created_at=excluded.created_at`,
		phone, string(data), time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetPendingWait %s: %v", phone, err)
	}
}

func (s *sqliteStore) GetPendingWait(phone string) (PendingWait, bool) {
	var data string
	err := s.db.QueryRow(`SELECT data FROM pending_wait WHERE phone = ?`, phone).Scan(&data)
	if err == sql.ErrNoRows {
		return PendingWait{}, false
	}
	if err != nil {
		log.Printf("[sqlite] GetPendingWait %s: %v", phone, err)
		return PendingWait{}, false
	}
	var w PendingWait
	if err := json.Unmarshal([]byte(data), &w); err != nil {
		log.Printf("[sqlite] GetPendingWait unmarshal %s: %v", phone, err)
		return PendingWait{}, false
	}
	return w, true
}

func (s *sqliteStore) PendingWaits(max time.Duration) map[string]PendingWait {
	out := map[string]PendingWait{}
	rows, err := s.db.Query(`SELECT phone, data FROM pending_wait WHERE created_at >= ?`,
		time.Now().Add(-max).Unix())
	if err != nil {
		log.Printf("[sqlite] PendingWaits: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var phone, data string
		if err := rows.Scan(&phone, &data); err != nil {
			log.Printf("[sqlite] PendingWaits scan: %v", err)
			continue
		}
		var w PendingWait
		if err := json.Unmarshal([]byte(data), &w); err != nil {
			log.Printf("[sqlite] PendingWaits unmarshal %s: %v", phone, err)
			continue
		}
		out[phone] = w
	}
	return out
}

func (s *sqliteStore) ClearPendingWait(phone string) {
	if _, err := s.db.Exec(`DELETE FROM pending_wait WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearPendingWait %s: %v", phone, err)
	}
}

func (s *sqliteStore) ClearPendingVerification(phone string) {
	if _, err := s.db.Exec(`DELETE FROM pending_verif WHERE phone = ?`, phone); err != nil {
		log.Printf("[sqlite] ClearPendingVerification %s: %v", phone, err)
	}
}

// --- Hilos de Telegram ---

func (s *sqliteStore) GetTelegramThread(phone string) (int64, bool) {
	var id int64
	err := s.db.QueryRow(`SELECT thread_id FROM telegram_threads WHERE phone = ?`, phone).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, false
	}
	if err != nil {
		log.Printf("[sqlite] GetTelegramThread %s: %v", phone, err)
		return 0, false
	}
	// La fila puede existir con thread_id=0: MarcarAvisoInicio la crea así (INSERT con 0) para
	// registrar el aviso ANTES de que el hilo exista. Un 0 significa "todavía no hay hilo real",
	// no "el hilo es el 0" — devolver true aquí hacía que hiloDe creyera que ya estaba creado y
	// mandara todo al General. Por eso el ok es id>0, no la mera existencia de la fila.
	return id, id > 0
}

func (s *sqliteStore) SetTelegramThread(phone string, threadID int64) {
	if _, err := s.db.Exec(`
        INSERT INTO telegram_threads(phone, thread_id, avisado_at, created_at) VALUES(?, ?, 0, ?)
        ON CONFLICT(phone) DO UPDATE SET thread_id = excluded.thread_id`,
		phone, threadID, time.Now().Unix()); err != nil {
		log.Printf("[sqlite] SetTelegramThread %s: %v", phone, err)
	}
}

// MarcarAvisoInicio devuelve true solo si toca avisar (no se avisó dentro de `ventana`). La
// comprobación y la marca van en un solo UPDATE condicional para que dos mensajes que lleguen a
// la vez (cada webhook corre en su goroutine) no generen dos avisos del mismo inicio.
func (s *sqliteStore) MarcarAvisoInicio(phone string, ventana time.Duration) bool {
	ahora := time.Now().Unix()
	corte := ahora - int64(ventana.Seconds())
	res, err := s.db.Exec(`
        INSERT INTO telegram_threads(phone, thread_id, avisado_at, created_at) VALUES(?, 0, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET avisado_at = excluded.avisado_at
          WHERE telegram_threads.avisado_at < ?`, phone, ahora, ahora, corte)
	if err != nil {
		log.Printf("[sqlite] MarcarAvisoInicio %s: %v", phone, err)
		return false
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false
	}
	return n > 0
}

// MarcarAvisoSondeo: igual que MarcarAvisoInicio pero para el aviso de posible sondeo.
func (s *sqliteStore) MarcarAvisoSondeo(phone string, ventana time.Duration) bool {
	ahora := time.Now().Unix()
	corte := ahora - int64(ventana.Seconds())
	res, err := s.db.Exec(`
        INSERT INTO telegram_threads(phone, thread_id, sondeo_at, created_at) VALUES(?, 0, ?, ?)
        ON CONFLICT(phone) DO UPDATE SET sondeo_at = excluded.sondeo_at
          WHERE telegram_threads.sondeo_at < ?`, phone, ahora, ahora, corte)
	if err != nil {
		log.Printf("[sqlite] MarcarAvisoSondeo %s: %v", phone, err)
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0
}

// Package conversation guarda el historial de cada cliente y su última ubicación GPS.
//
// Expone una interfaz Store con dos implementaciones intercambiables:
//   - memStore   → en memoria (desarrollo; se pierde al reiniciar). Ver mem.go.
//   - redisStore → en Redis con expiración (producción; sobrevive reinicios y varias
//     instancias). Ver redis.go.
//
// main.go elige cuál según el entorno; el resto del proyecto depende solo de esta interfaz.
package conversation

import (
	"strings"
	"time"

	"google.golang.org/genai"
)

// maxTurns es solo una RED DE SEGURIDAD contra crecimiento sin límite (un cliente que manda
// cientos de mensajes en una sola sesión), NO el delimitador de la conversación. El límite
// real de una conversación es la SESIÓN: empieza con el primer mensaje tras un periodo de
// inactividad y termina al concretar el pedido, derivar al dueño o quedar inactiva
// (ver SessionGap y la lógica de sesión en cmd/bot). Por eso se mantiene alto: dentro de una
// misma sesión NUNCA queremos truncar y perder contexto a mitad de un pedido.
const maxTurns = 100

// SessionGap es el tiempo de inactividad tras el cual el próximo mensaje del cliente se
// considera una conversación NUEVA (se limpia el historial anterior para arrancar fresco).
// Decisión de David (2026-08): la memoria del bot dura la VENTANA COMPLETA de 24 horas de
// WhatsApp — ningún evento (espera, entrega, cancelación) la borra; solo el paso de 24h.
const SessionGap = 24 * time.Hour

// RatingTTL es cuánto vale una calificación pendiente. Pasado este tiempo se descarta sola:
// sin esto, un pendiente sin responder hacía que el bot pidiera la calificación en el saludo
// de CADA conversación nueva, para siempre.
const RatingTTL = 24 * time.Hour

// VidaEsperaPDP es cuánto dura la espera de respuesta al menú de protección de datos.
//
// HACE FALTA PORQUE ESA ESPERA BLOQUEA. Mientras está viva, la compuerta impide registrar
// pedidos y consultar cédulas (es lo que arregla el agujero del 21/09), así que sin caducidad un
// cliente que recibió el menú, no contestó y volvió dos días después se quedaría sin poder pedir
// gas para siempre, y en silencio: nadie se entera de que ese número ya no compra.
//
// 24 horas, igual que SessionGap y RatingTTL: si vuelve al día siguiente es otra conversación, y
// lo correcto es preguntarle de nuevo —no dar por buena ni por mala una respuesta que nunca dio—.
const VidaEsperaPDP = 24 * time.Hour

// Modos de un chat para el control humano (takeover).
const (
	ChatModeBot   = "bot"   // el bot responde normalmente
	ChatModeHuman = "human" // control manual: el bot NO responde; contesta un humano desde la web
)

// LoggedMessage es una línea del registro de auditoría (message_log): todo lo dicho en la
// conversación, incluidas las notificaciones del sistema. Se conserva varios días (durable, NO lo
// borra ClearHistory ni el TTL corto del historial del bot), para revisar/gestionar desde la web.
type LoggedMessage struct {
	Role      string `json:"role"` // "user" (cliente) | "model" (bot) | "system" (notificación) | "human" (respuesta manual)
	Content   string `json:"content"`
	CreatedAt int64  `json:"created_at"` // unix (segundos)
}

// ConversationSummary resume un chat para la lista de conversaciones de la web.
type ConversationSummary struct {
	Phone       string `json:"phone"`
	Mode        string `json:"mode"`
	LastMessage string `json:"last_message"`
	LastAt      int64  `json:"last_at"`
	// LastRole dice quien hablo de ultimo ("user" o "model"/"system"). Sirve para saber si la
	// conversacion quedo esperando al CLIENTE, que es la unica que tiene sentido cerrar.
	LastRole string `json:"last_role"`
	// Para separar los chats en el panel: sin estas banderas todas las conversaciones se ven
	// iguales y no se distingue cual esta agendada, cual quedo esperando conductor y cual ya
	// se resolvio.
	Programado bool `json:"programado"` // tiene una entrega agendada pendiente
	EnEspera   bool `json:"en_espera"`  // quedo esperando conductor / sin pedido asignado
	// NoAsignado: su pedido se quedo sin conductor y todavia nadie lo ha resuelto. Lo calcula
	// el BACKEND con su propia base y sobreescribe lo que venga de aqui.
	NoAsignado bool `json:"no_asignado"`
	// Armando: tiene un pedido a medio armar y vigente (dijo color o cantidad y todavía no se
	// registra). Lo pone el endpoint del panel; el panel lo muestra como "Registrando pedido".
	Armando bool `json:"armando"`
	// NoLeido: el cliente escribio despues de la ultima vez que alguien abrio este chat en el
	// panel. Que el bot ya le haya contestado no cuenta: lo que se marca es si una PERSONA lo
	// vio, igual que en WhatsApp.
	NoLeido bool `json:"no_leido"`
}

// Estados de un ticket de soporte.
const (
	TicketAbierto = "abierto"
	TicketCerrado = "cerrado"
)

// Estados de un pedido PROGRAMADO (entrega agendada fuera de horario).
const (
	SchedulePendiente   = "pendiente"   // esperando que llegue la hora propuesta
	ScheduleConfirmando = "confirmando" // ya se le escribió al cliente; esperando su "sí"
	ScheduleConfirmado  = "confirmado"  // el cliente confirmó y el pedido real se registró
	// ScheduleEnEspera: el cliente confirmó pero no había repartidor libre, así que el pedido
	// está en la cola de asignación y TODAVÍA no existe en el backend. Es un estado aparte y no
	// "confirmado" porque si no el panel miente: decía confirmado y en Pedidos no había nada.
	ScheduleEnEspera = "buscando_repartidor"
	// ScheduleSinRepartidor: se acabaron los 5 minutos de busqueda sin nadie libre. El pedido
	// pasa a la lista de No asignados para que alguien lo gestione a mano.
	ScheduleSinRepartidor = "sin_repartidor"
	ScheduleExpirado      = "expirado" // no confirmó / venció la ventana de 24h
)

// ScheduledOrder es una entrega PROGRAMADA: el cliente escribió fuera del horario laboral y
// agendó una hora (dentro del horario y de la ventana de 24h de WhatsApp). A la hora propuesta
// el scheduler le escribe para confirmar; si confirma, se registra el pedido real.
type ScheduledOrder struct {
	ID             int64   `json:"id"`
	Phone          string  `json:"phone"`
	Identificacion string  `json:"identificacion"`
	Nombres        string  `json:"nombres"`
	IDCategoria    int     `json:"idcategoria"`
	IDProducto     int     `json:"idproducto"`
	IDColor        int     `json:"idcolor"`
	Cantidad       int     `json:"cantidad"`
	IDTipoPago     int     `json:"idtipopago"`
	ProductoNombre string  `json:"producto_nombre"`
	ColorNombre    string  `json:"color_nombre"`
	Latitude       float64 `json:"latitude"`
	Longitude      float64 `json:"longitude"`
	HoraPropuesta  int64   `json:"hora_propuesta"` // unix
	Estado         string  `json:"estado"`
	ConfirmSentAt  int64   `json:"confirm_sent_at"`
	CreatedAt      int64   `json:"created_at"`
}

// Ticket es un caso de SOPORTE creado cuando el bot escala (cliente pide un humano, la IA no
// puede resolver, o hubo un error técnico). Se gestiona desde el panel: un agente lo revisa,
// interactúa con el cliente (chat/llamada) y lo cierra escribiendo la solución.
type Ticket struct {
	ID        int64  `json:"id"`
	Phone     string `json:"phone"`
	Motivo    string `json:"motivo"`
	Resumen   string `json:"resumen"`
	Estado    string `json:"estado"` // "abierto" | "cerrado"
	Solucion  string `json:"solucion"`
	CreatedAt int64  `json:"created_at"`
	ClosedAt  int64  `json:"closed_at"` // 0 si sigue abierto
}

// Location es la última ubicación GPS que compartió un cliente por WhatsApp.
// Se usa para registrar el pedido en el backend, que requiere latitude/longitude.
type Location struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	// UpdatedAt: cuando la compartio. Sirve para saber si es de ESTA conversacion o de otro
	// dia, que es lo que decide si hay que confirmarla antes de entregar.
	UpdatedAt int64 `json:"updated_at"`
}

// Account son las credenciales y tokens georoutes de un cliente de WhatsApp. El backend genera
// username/password al dar de alta la cuenta; el bot los guarda (durables) y los reutiliza para
// autenticar (login → JWT). Los JWT se cachean aquí para no re-hacer login en cada pedido.
type Account struct {
	Username string `json:"username"`
	Password string `json:"password"`
	UserID   int    `json:"user_id"`
	JWT      string `json:"jwt"`
	Refresh  string `json:"refresh"`
}

// Profile son los datos personales del cliente que se piden para un pedido. Se guardan
// (durables) tras el primer pedido para NO volver a pedírselos en pedidos siguientes:
// un cliente recurrente solo comparte ubicación y elige producto.
type Profile struct {
	Identificacion string `json:"identificacion"`
	Nombres        string `json:"nombres"`
	Correo         string `json:"correo"`
	// PerfilWhatsApp es el nombre que el cliente puso en SU perfil de WhatsApp. Se guarda
	// aparte de Nombres a propósito: Nombres es el nombre legal que va al backend con la
	// cédula, y este es solo para saludarlo y para no tener que adivinarlo del texto.
	PerfilWhatsApp string `json:"perfil_whatsapp"`
}

// ItemPedido es una línea de un pedido: un color/marca y cuántos cilindros de ese color.
// Cantidad 0 significa "color elegido, cantidad aún no dicha" (solo válido en la ficha).
type ItemPedido struct {
	Color    string `json:"color"`
	Cantidad int    `json:"cantidad"`
}

// LastOrder es el resumen del último pedido exitoso de un cliente. Se guarda (durable) para
// ofrecerle repetir lo mismo cuando vuelve, en lugar de preguntarle todo desde cero.
//
// Guarda TAMBIÉN a dónde se entregó: sin eso "repetir lo mismo" solo puede decir "2 Blanco" y
// el cliente no sabe si va a su casa o a donde pidió la última vez desde el trabajo.
type LastOrder struct {
	Producto string `json:"producto"` // nombre del producto (ej: "GAS 23KG")
	Color    string `json:"color"`    // color/marca del cilindro
	Cantidad int    `json:"cantidad"` // cantidad de cilindros
	Fecha    string `json:"fecha"`    // fecha del pedido, formato legible (dd/mm/aaaa)

	// Items es el pedido COMPLETO cuando tuvo más de un color (Fase C1). Con un solo color va
	// vacío y valen Producto/Color/Cantidad, que se conservan tal cual por compatibilidad: los
	// pedidos guardados antes de C1 no tienen esta lista y todo lo que los lee sigue andando.
	Items []ItemPedido `json:"items,omitempty"`

	// Dónde se entregó. Alias es el nombre que el cliente le puso ("Casa", Fase B) y Direccion
	// la calle que resolvió el backend; se prefiere Alias por ser lo que él reconoce.
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Alias     string  `json:"alias"`
	Direccion string  `json:"direccion"`
}

// ItemsDelPedido devuelve las líneas del pedido: la lista si la hay (multicolor), o la línea
// única armada con los campos clásicos. Así quien lo consume no distingue épocas del dato.
func (l LastOrder) ItemsDelPedido() []ItemPedido {
	if len(l.Items) > 0 {
		return l.Items
	}
	if l.Color == "" && l.Cantidad == 0 {
		return nil
	}
	return []ItemPedido{{Color: l.Color, Cantidad: l.Cantidad}}
}

// Destino devuelve a dónde se entregó el pedido, en el texto que el cliente reconoce.
//
// Con nombre Y calle da las dos ("Casa (Av. Solano 123)"): el nombre solo no permite detectar que
// guardó mal la ubicación, y la calle sola no le dice cuál de sus direcciones es. Antes devolvía
// solo el alias cuando existía, así que el cliente confirmaba "a Casa" sin poder ver si esa "Casa"
// apunta a donde él cree — y mandar el gas a otra casa es el error más caro del negocio.
//
// Devuelve "" si el pedido es anterior a esta función (los viejos no guardaban ubicación) o si lo
// único que hay es el texto de respaldo con las coordenadas. Con "" NO se menciona destino: el bot
// pide la ubicación como siempre, en vez de inventar a dónde va el gas.
func (l LastOrder) Destino() string {
	alias, calle := strings.TrimSpace(l.Alias), strings.TrimSpace(l.Direccion)
	// 'WhatsApp' es el alias interno que pone el backend en cada pedido del bot, no un nombre que
	// el cliente eligió: no se le puede decir "te lo envío otra vez a WhatsApp".
	if strings.EqualFold(alias, AliasInternoWhatsApp) {
		alias = ""
	}
	// Y el respaldo que escribe el backend cuando solo tuvo el pin son las coordenadas
	// disfrazadas de dirección: mostrárselas es peor que no decirle nada.
	if EsTextoDeRelleno(calle) {
		calle = ""
	}
	switch {
	case alias != "" && calle != "":
		return alias + " (" + calle + ")"
	case alias != "":
		return alias
	default:
		return calle
	}
}

// AliasInternoWhatsApp es el nombre que el backend le pone a la dirección que el bot crea en cada
// pedido. No lo eligió el cliente, así que nunca se le muestra como destino.
const AliasInternoWhatsApp = "WhatsApp"

// PrefijoDireccionRespaldo es el comienzo del texto que el backend guarda cuando no pudo resolver
// una calle y solo tenía el pin ("Ubicación compartida por WhatsApp (-2.9, -79.0)").
const PrefijoDireccionRespaldo = "Ubicación compartida"

// EsTextoDeRelleno: lo que el backend escribe cuando no tiene una calle ("Ubicación compartida por WhatsApp (-2.8,
// -79.0)", "Ubicación de Casa (compartida por WhatsApp)", 24/12). No es una dirección que se le pueda decir al cliente.
func EsTextoDeRelleno(calle string) bool {
	c := strings.TrimSpace(calle)
	if strings.HasPrefix(c, PrefijoDireccionRespaldo) {
		return true
	}
	return strings.HasPrefix(c, "Ubicación de ") && strings.Contains(c, "(compartida")
}

// PendingRating indica que un pedido del cliente acaba de ser ENTREGADO y el bot le pidió
// calificar al conductor. Mientras exista, si el cliente manda una calificación (1-5), el
// bot la registra contra este pedido/conductor. Transitorio: se limpia al calificar o al
// arrancar una sesión nueva.
type PendingRating struct {
	PedidoID  int    `json:"pedido_id"`
	Conductor string `json:"conductor"`
}

// PendingDeliveryCheck marca que hay un pedido del FLUJO MANUAL (posible conductor / verificado sin
// app) del que el bot debe preguntarle al cliente si ya se lo entregaron. En ese flujo NADIE marca
// la entrega (no hay app de conductor que cierre el pedido): el único que sabe si llegó es el
// cliente. El bot programa la pregunta ~30 min después de confirmar el pedido; cuando el cliente
// responde Sí, el bot llama al backend para cerrarlo; si responde No, le pide que avise al llegar.
//
// Preguntado marca que la pregunta ya salió y el bot espera la respuesta [Sí/No] (igual que
// PendingWait.EsperandoRespuesta): así el dispatcher sabe interpretar el próximo mensaje del
// cliente como respuesta a ESTA pregunta y no como un turno normal del modelo.
type PendingDeliveryCheck struct {
	PedidoID    int    `json:"pedido_id"`
	Conductor   string `json:"conductor"`
	ModoDatos   string `json:"modo_datos"`   // "sin_tracking" | "solo_nombre" (por qué es manual)
	PreguntarEn int64  `json:"preguntar_en"` // unix ts en que toca preguntar (~30 min tras el pedido)
	Preguntado  bool   `json:"preguntado"`   // ya se le preguntó y se espera respuesta Sí/No inmediata
	// EsperaYaLlego se activa cuando el cliente respondió que AÚN no le entregan: el bot deja de
	// esperar un Sí/No y queda a la escucha de un aviso futuro ("ya llegó"). Sin este segundo
	// estado, un "ya llegó" posterior no tendría cómo cerrar el pedido y quedaría abierto para
	// siempre — justo lo que este chequeo existe para evitar.
	EsperaYaLlego bool `json:"espera_ya_llego"`
}

// OrderDraft es un pedido ya recopilado que quedó EN PAUSA esperando la verificación OTP
// del cliente. Se guarda (transitorio) para poder RETOMAR el pedido automáticamente en
// cuanto el cliente valida su código, sin depender de que la IA recuerde el historial.
type OrderDraft struct {
	Color    string `json:"color"`
	Cantidad int    `json:"cantidad"`
}

// PendingWaitItem es una línea (producto+color ya resueltos contra el catálogo) de un pedido
// que quedó esperando conductor.
type PendingWaitItem struct {
	IDCategoria    int    `json:"idcategoria"`
	IDProducto     int    `json:"idproducto"`
	IDColor        int    `json:"idcolor"`
	Cantidad       int    `json:"cantidad"`
	ProductoNombre string `json:"producto_nombre"`
	ColorNombre    string `json:"color_nombre"`
}

// PendingWait es un pedido que NO encontró conductor y quedó a la espera porque el cliente
// eligió esperar (~5 min). Guarda lo necesario para REINTENTAR la asignación; la ubicación y la
// cuenta se leen del store (ya están). Transitorio: se limpia al asignar, cancelar o expirar.
type PendingWait struct {
	IDCategoria    int    `json:"idcategoria"`
	IDProducto     int    `json:"idproducto"`
	IDColor        int    `json:"idcolor"`
	Cantidad       int    `json:"cantidad"`
	IDTipoPago     int    `json:"idtipopago"`
	ProductoNombre string `json:"producto_nombre"`
	ColorNombre    string `json:"color_nombre"`
	Identificacion string `json:"identificacion"`
	Nombres        string `json:"nombres"`
	// Items es el pedido completo cuando tuvo varios colores (Fase C1); vacío en el pedido de
	// un color de siempre (valen los campos de arriba). En SQLite viaja dentro del mismo JSON,
	// así que las esperas guardadas antes de C1 se leen igual.
	Items []PendingWaitItem `json:"items,omitempty"`
	// IDBusqueda es la busqueda abierta en el BACKEND (con BOT_USAR_BUSQUEDA encendido). Sirve
	// para consultar su estado y para cerrarla si el cliente se arrepiente. Cero cuando la
	// espera la maneja el bot como antes.
	IDBusqueda int `json:"idbusqueda,omitempty"`
	// EsperandoRespuesta marca que se le ofrecio el menu y todavia no contesta. La busqueda se
	// consulta cada pocos segundos y se queda en SIN_CONDUCTOR mientras el cliente no responde:
	// sin esta marca se le mandaria el mismo menu una y otra vez. Se limpia en cuanto contesta,
	// para que la SIGUIENTE ronda pueda volver a preguntarle.
	//
	// Antes se llamaba PreguntoEspera y no se limpiaba nunca: por eso a Carlos (23/09) se le
	// pregunto una sola vez y, cuando esa espera vencio, se le despidio sin volver a consultarle.
	EsperandoRespuesta bool `json:"esperando_respuesta,omitempty"`
	// RondaEspera es cuantas veces ya se le ofrecio esperar. Decide QUE se le ofrece: en las
	// primeras puede seguir esperando, y en la ultima solo le quedan reprogramar o cancelar
	// (ver rondasConEspera en el agente).
	RondaEspera int `json:"ronda_espera,omitempty"`
	// UltimaRondaAt es el unix en que se le ofrecio la ultima ronda. El freno entre rondas tiene
	// que ser el TIEMPO (BOT_ESPERA_RONDA_MIN), no "que el cliente no haya contestado".
	//
	// Con lo segundo -lo unico que habia- un cliente ATENTO se castigaba a si mismo: Edison
	// (25/09) contesto "Esperar" dos veces seguidas y agoto sus TRES rondas en 56 segundos, en
	// vez de en los 30 minutos que le correspondian. Al contestar se limpiaba EsperandoRespuesta
	// y, 7 segundos despues (lo que tarda el bot en volver a preguntarle al backend), el estado
	// seguia en SIN_CONDUCTOR y se le ofrecia la ronda siguiente. Quien ignoraba el mensaje
	// conservaba sus rondas.
	UltimaRondaAt int64 `json:"ultima_ronda_at,omitempty"`
	// ColorAlternoOfrecido: durante esta espera ya se le ofrecio el color equivalente (una sola
	// vez: si dijo que no, no se le insiste). ChequeoColorAt es el unix de la ultima consulta de
	// alternativas, para no preguntarle al backend en cada vuelta de 7 s.
	ColorAlternoOfrecido bool `json:"color_alterno_ofrecido,omitempty"`
	// RespaldoOfrecido: ya se le ofreció el color equivalente del camión de Ubi (una vez por espera).
	RespaldoOfrecido bool  `json:"respaldo_ofrecido,omitempty"`
	ChequeoColorAt   int64 `json:"chequeo_color_at,omitempty"`
}

// Lineas devuelve las líneas de la espera: la lista si la hay, o la única de los campos
// clásicos. El reintento de asignación y el registro de no-asignados iteran esto sin saber si
// el pedido fue de uno o de varios colores.
func (w PendingWait) Lineas() []PendingWaitItem {
	if len(w.Items) > 0 {
		return w.Items
	}
	if w.IDProducto == 0 {
		return nil
	}
	return []PendingWaitItem{{
		IDCategoria: w.IDCategoria, IDProducto: w.IDProducto, IDColor: w.IDColor,
		Cantidad: w.Cantidad, ProductoNombre: w.ProductoNombre, ColorNombre: w.ColorNombre,
	}}
}

// PendingColorSwap es la oferta de cambio de color esperando el sí/no del cliente.
type PendingColorSwap struct {
	ColorOriginal string `json:"color_original"`
	ColorAlterno  string `json:"color_alterno"`
	Cantidad      int    `json:"cantidad"`
	// DuranteEspera: la oferta salio MIENTRAS el cliente esperaba repartidor para su color (el
	// conductor con el color equivalente aparecio despues). Ahi "no" significa "sigo esperando el
	// mio", no "dejalo": la busqueda sigue abierta.
	DuranteEspera bool `json:"durante_espera,omitempty"`
	// Respaldo: la oferta es del repartidor de RESPALDO (el camión de Ubi), que lleva el color
	// equivalente. "Sí" cambia el color de la búsqueda IDBusqueda a IDColorAlterno y se la asigna;
	// "no" es "espero el mío" (se acepta la espera en el backend).
	Respaldo       bool `json:"respaldo,omitempty"`
	IDColorAlterno int  `json:"id_color_alterno,omitempty"`
	IDBusqueda     int  `json:"id_busqueda,omitempty"`
	// SinConductor (09/12): la oferta salió cuando venció la búsqueda inicial (SIN_CONDUCTOR), en
	// lugar del "¿deseas esperar?". Su "no, espero el mío" acepta la espera en el backend.
	SinConductor bool `json:"sin_conductor,omitempty"`
	// IDPedido (18/10, backend core/georoutes/color_alterno.py): la oferta es para un pedido que YA
	// EXISTE y se quedó sin otro repartidor de su color. "Sí" le pide al backend que cambie ESE
	// pedido a IDColorAlterno (pedidoCambioColor); "no" es "sigo esperando el mío" y no se toca
	// nada. OfrecidoAt es cuándo se le preguntó: pasado un rato la oferta ya no se intercepta.
	IDPedido   int   `json:"id_pedido,omitempty"`
	OfrecidoAt int64 `json:"ofrecido_at,omitempty"`
}

// PendingGuardarUbicacion es la oferta de guardar la ubicación recién compartida con un nombre
// ("¿La guardo como Casa?"), esperando la respuesta del cliente. Guarda las coordenadas de esa
// ubicación concreta: entre la pregunta y la respuesta el cliente puede compartir otra, y el
// nombre tiene que ir a la que se le preguntó, no a la última que llegó.
type PendingGuardarUbicacion struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// Consentimiento es la respuesta del cliente a las políticas de protección de datos.
//
// Se guarda por TELÉFONO porque se pide ANTES de tener la cédula: es la única llave disponible
// en ese momento. El registro definitivo del backend va por cédula (ProteccionDatos), que es lo
// que identifica a una persona; este es el puente entre los dos momentos.
//
// DURABLE a propósito, en tabla y no en memoria: es la prueba de que el cliente dio (o negó) su
// permiso. Un reinicio del bot no puede borrar un consentimiento legal, ni volver a preguntarle
// a quien ya respondió.
type Consentimiento struct {
	// Acepta es la respuesta: true aceptó, false se negó. Que el registro EXISTA es lo que
	// significa "ya respondió"; este campo dice qué respondió.
	Acepta bool `json:"acepta"`
	// Fecha es cuándo respondió. Es parte del registro legal, no un dato de depuración.
	Fecha time.Time `json:"fecha"`
	// Sincronizado dice si la respuesta ya se registró en el backend por cédula. Mientras sea
	// false, el consentimiento vive solo aquí y hay que reintentar el envío.
	//
	// Una negativa NUNCA se sincroniza: quien se niega no da su cédula, así que no hay llave con
	// la que registrarla en el backend, y guardar el dato de quien negó el permiso para tratarlo
	// sería justo lo contrario de lo que pidió.
	Sincronizado bool `json:"sincronizado"`
}

// PedidoEnCurso es la ficha del pedido que se va armando EN LA CONVERSACIÓN, antes de
// registrarse. Antes esto no existía: color y cantidad solo vivían en la transcripción del
// chat, y cuando el código necesitaba saberlos (para rescatar un pedido que el modelo confirmó
// sin registrar) tenía que releer 30 mensajes y ADIVINARLOS con heurísticas de texto.
//
// Con esta ficha el bot sabe en todo momento qué tiene y qué le falta: los candados dejan de
// adivinar y el prompt puede decirle al modelo "ya tienes color y cantidad, FALTA la ubicación"
// en vez de esperar que lo deduzca del historial.
type PedidoEnCurso struct {
	Color    string `json:"color"`    // vacío = aún no elegido (el item que se elige AHORA)
	Cantidad int    `json:"cantidad"` // 0 = aún no dicha
	Hora     string `json:"hora"`     // "HH:MM" 24h; vacío = entrega inmediata
	Flujo    string `json:"flujo"`    // FlujoInmediato | FlujoProgramacion
	// Items son las líneas YA CERRADAS de un pedido de varios colores (Fase C1): cuando el
	// cliente, con un color y cantidad completos, nombra OTRO color, la línea en curso pasa
	// aquí y Color/Cantidad quedan libres para la siguiente. Con un solo color va vacío y todo
	// se comporta como siempre. Nació del caso de David (10/09): pidió "Blanco y amarillo" y la
	// ficha, con un solo Color, se quedó únicamente con el último.
	Items     []ItemPedido `json:"items,omitempty"`
	UpdatedAt time.Time    `json:"updated_at"`
}

// Flujos posibles de un PedidoEnCurso.
const (
	FlujoInmediato    = "inmediato"
	FlujoProgramacion = "programacion"
)

// Vacio dice si la ficha no tiene ningún dato útil (no vale la pena guardarla ni mostrarla).
func (p PedidoEnCurso) Vacio() bool {
	return p.Color == "" && p.Cantidad == 0 && p.Hora == "" && len(p.Items) == 0
}

// Lineas devuelve TODAS las líneas del pedido en curso: las ya cerradas más la que se está
// eligiendo (si tiene color). Es la vista única que consumen el prompt y los rescates: nadie
// más tiene que saber que la ficha guarda el item en curso aparte.
func (p PedidoEnCurso) Lineas() []ItemPedido {
	lineas := append([]ItemPedido(nil), p.Items...)
	if p.Color != "" {
		lineas = append(lineas, ItemPedido{Color: p.Color, Cantidad: p.Cantidad})
	}
	return lineas
}

// PrimeraSinCantidad es la línea por la que hay que preguntar "¿cuántos?": la PRIMERA sin
// cantidad, en el orden en que el cliente nombró los colores. Es la misma que llena un número
// suelto (ver cantidadSuelta en agent/encurso.go): el prompt, los rescates y la ficha tienen que
// hablar de la misma línea, o el cliente responde "2" a una pregunta y se anota en otra (Alicia,
// 08/10: le preguntaron por los amarillos y el 2 quedó en los blancos).
func (p PedidoEnCurso) PrimeraSinCantidad() (ItemPedido, bool) {
	for _, l := range p.Lineas() {
		if l.Cantidad < 1 {
			return l, true
		}
	}
	return ItemPedido{}, false
}

// Completo dice si el pedido está listo para registrarse: al menos una línea y TODAS con color
// y cantidad. Una línea a medias ("amarillo" sin cuántos) significa que aún falta preguntar.
func (p PedidoEnCurso) Completo() bool {
	lineas := p.Lineas()
	if len(lineas) == 0 {
		return false
	}
	for _, l := range lineas {
		if l.Color == "" || l.Cantidad < 1 {
			return false
		}
	}
	return true
}

// Store es el almacén de estado conversacional por número de teléfono.
// Las operaciones no devuelven error a propósito: un fallo del backend de estado
// se registra y degrada de forma segura (p. ej. historial vacío), sin tumbar el chat.
type Store interface {
	// History devuelve una copia del historial del cliente (vacío si es nuevo).
	History(phone string) []*genai.Content
	// AppendUser añade un turno del cliente al historial.
	AppendUser(phone, text string)
	// AppendModel añade un turno del modelo al historial.
	AppendModel(phone, text string)
	// SetLocation guarda la última ubicación compartida por el cliente.
	SetLocation(phone string, lat, lng float64)
	// GetLocation devuelve la última ubicación del cliente (ok=false si no hay).
	GetLocation(phone string) (Location, bool)
	// ClearLocation olvida la ubicacion guardada del cliente. Se usa cuando dice que la
	// entrega va a otra direccion: si no se borra, el proximo intento volveria a proponerla.
	ClearLocation(phone string)
	// SetDireccionTexto guarda la direccion legible de la ultima ubicacion del cliente.
	SetDireccionTexto(phone, direccion string)
	// GetDireccionTexto devuelve esa direccion (ok=false si no se conoce).
	GetDireccionTexto(phone string) (string, bool)
	// SetPedidoEsperandoDireccion deja el pedido en pausa hasta que el cliente confirme a que
	// direccion se le envia. Recibe TODAS las lineas del pedido (una si es de un solo color).
	SetPedidoEsperandoDireccion(phone string, items []ItemPedido)
	// GetPedidoEsperandoDireccion devuelve las lineas del pedido en pausa (ok=false si no hay).
	GetPedidoEsperandoDireccion(phone string) ([]ItemPedido, bool)
	// ClearPedidoEsperandoDireccion quita la pausa.
	ClearPedidoEsperandoDireccion(phone string)
	// SetAccount guarda las credenciales georoutes del cliente (durables).
	SetAccount(phone string, account Account)
	// GetAccount devuelve las credenciales georoutes del cliente (ok=false si no hay).
	GetAccount(phone string) (Account, bool)
	// ClearHistory elimina todo el historial de conversación de un cliente. Se usa
	// cuando se deriva al dueño, para que el próximo mensaje arranque fresco sin que
	// la IA repita "ya derivé al dueño" del historial anterior.
	ClearHistory(phone string)
	// SetProfile guarda los datos personales del cliente (durables) para no re-pedirlos.
	SetProfile(phone string, profile Profile)
	// GetProfile devuelve los datos personales del cliente (ok=false si no hay).
	GetProfile(phone string) (Profile, bool)
	// SetLastOrder guarda el resumen del último pedido exitoso del cliente (durable).
	SetLastOrder(phone string, order LastOrder)
	// GetLastOrder devuelve el último pedido exitoso del cliente (ok=false si no hay).
	GetLastOrder(phone string) (LastOrder, bool)
	// LastActivity devuelve el instante del último mensaje del cliente (ok=false si no hay).
	// Sirve para delimitar sesiones: si pasó más de SessionGap, el próximo mensaje inicia
	// una conversación nueva.
	LastActivity(phone string) (time.Time, bool)
	// TouchActivity registra que hubo actividad del cliente ahora (para el control de sesión).
	TouchActivity(phone string)
	// SetOrderDraft guarda un pedido en pausa a la espera de verificación OTP (transitorio).
	SetOrderDraft(phone string, draft OrderDraft)
	// GetOrderDraft devuelve el pedido en pausa por OTP (ok=false si no hay).
	GetOrderDraft(phone string) (OrderDraft, bool)
	// ClearOrderDraft elimina el pedido en pausa por OTP.
	ClearOrderDraft(phone string)
	// SetPendingVerification marca al cliente como pendiente de verificación OTP.
	// Mientras esté en este estado, el bot trata el próximo mensaje como el código de
	// verificación en lugar de pasarlo a la IA.
	SetPendingVerification(phone string, account Account)
	// GetPendingVerification devuelve los datos de verificación pendiente.
	GetPendingVerification(phone string) (Account, bool)
	// ClearPendingVerification elimina el estado de verificación pendiente.
	ClearPendingVerification(phone string)
	// SetPendingRating marca que el cliente tiene un pedido recién entregado por calificar.
	SetPendingRating(phone string, rating PendingRating)
	// GetPendingRating devuelve el pedido pendiente de calificación (ok=false si no hay).
	GetPendingRating(phone string) (PendingRating, bool)
	// ClearPendingRating elimina el estado de calificación pendiente.
	ClearPendingRating(phone string)
	// SetPendingDeliveryCheck marca que hay un pedido del flujo manual del que preguntar la entrega.
	SetPendingDeliveryCheck(phone string, chk PendingDeliveryCheck)
	// GetPendingDeliveryCheck devuelve el chequeo de entrega pendiente (ok=false si no hay).
	GetPendingDeliveryCheck(phone string) (PendingDeliveryCheck, bool)
	// ClearPendingDeliveryCheck elimina el chequeo de entrega (confirmado o descartado).
	ClearPendingDeliveryCheck(phone string)
	// PendingDeliveryChecks devuelve TODOS los chequeos de entrega vivos (con su teléfono), para
	// re-agendar las preguntas al arrancar el bot tras un reinicio.
	PendingDeliveryChecks() map[string]PendingDeliveryCheck
	// SetPendingColorSwap guarda la oferta de cambio de color pendiente de respuesta
	// (specs/cobertura-y-color-alterno.md): el cliente pidió un color sin conductor y se le
	// ofreció un equivalente que SÍ tiene. Vive hasta que responde o expira la sesión.
	SetPendingColorSwap(phone string, sw PendingColorSwap)
	// GetPendingColorSwap devuelve la oferta pendiente (ok=false si no hay).
	GetPendingColorSwap(phone string) (PendingColorSwap, bool)
	// ClearPendingColorSwap la elimina (respondió, o ya no aplica).
	ClearPendingColorSwap(phone string)

	// SetPendingGuardarUbicacion guarda la oferta de nombrar la ubicación recién compartida.
	SetPendingGuardarUbicacion(phone string, p PendingGuardarUbicacion)
	// GetPendingGuardarUbicacion devuelve esa oferta (ok=false si no hay).
	GetPendingGuardarUbicacion(phone string) (PendingGuardarUbicacion, bool)
	// ClearPendingGuardarUbicacion la elimina (respondió, o ya no aplica).
	ClearPendingGuardarUbicacion(phone string)

	// --- Consentimiento de protección de datos (durable; specs/consentimiento-proteccion-datos.md) ---
	// SetConsentimiento guarda la respuesta del cliente a las políticas de datos.
	SetConsentimiento(phone string, c Consentimiento)
	// GetConsentimiento devuelve esa respuesta (ok=false si TODAVÍA NO ha respondido).
	//
	// Los tres estados son distintos y no se pueden confundir: no respondió (ok=false), aceptó
	// (Acepta=true) y se negó (Acepta=false). Un bool solo no alcanza: "no ha respondido" y "dijo
	// no" llevan a caminos opuestos —al primero hay que preguntarle, al segundo NO.
	//
	// NO lo borra ClearHistory ni el cierre de ciclo: la conversación arranca limpia, pero el
	// consentimiento sobrevive para no volver a preguntarle a quien ya respondió.
	GetConsentimiento(phone string) (Consentimiento, bool)
	// SetConsentimientoPendiente marca que se le mandó el menú y se espera su respuesta.
	SetConsentimientoPendiente(phone string)
	// ConsentimientoPendiente dice si se le está esperando una respuesta al menú. Es lo que
	// permite resolver los botones en código, sin que el modelo interprete el "sí".
	//
	// CADUCA a las VidaEsperaPDP. Mientras la espera está viva el cliente no puede hacer pedidos
	// (la compuerta lo bloquea), así que no puede durar para siempre: quien recibió el menú, no
	// contestó y vuelve dos días después tiene que poder pedir gas. Al caducar se le vuelve a
	// preguntar, que es el resultado correcto.
	ConsentimientoPendiente(phone string) bool
	// ClearConsentimientoPendiente quita esa espera (respondió, o la conversación se cerró).
	ClearConsentimientoPendiente(phone string)
	// GetOpenTicket devuelve el ticket ABIERTO de ese cliente con ese mismo motivo, si existe.
	// Sirve para no crear #20, #21 y #22 por el mismo problema: el segundo reporte se suma al
	// primero en vez de abrir otro caso.
	GetOpenTicket(phone, motivo string) (Ticket, bool)
	// SetPedidoEnCurso guarda la ficha del pedido que se está armando en la conversación.
	SetPedidoEnCurso(phone string, p PedidoEnCurso)
	// GetPedidoEnCurso devuelve esa ficha (ok=false si no hay o si ya expiró la sesión).
	GetPedidoEnCurso(phone string) (PedidoEnCurso, bool)
	// ClearPedidoEnCurso olvida la ficha: al registrar el pedido, al cancelarlo, o al empezar
	// una conversación nueva.
	ClearPedidoEnCurso(phone string)
	// SetOrderPhone recuerda con qué teléfono de WhatsApp se hizo un pedido. Se usa para
	// contactar al cliente por el número CORRECTO cuando el backend avisa que se entregó,
	// aunque el Cliente.telefono del backend sea distinto (p. ej. clientes que se registraron
	// antes por la app con otro número).
	SetOrderPhone(pedidoID int, phone string)
	// GetOrderPhone devuelve el teléfono de WhatsApp asociado a un pedido (ok=false si no hay).
	GetOrderPhone(pedidoID int) (string, bool)
	// SetActivePedido guarda el id del pedido ACTIVO del cliente (el último creado), para poder
	// cancelarlo si el cliente lo pide por WhatsApp ("cancelar mi pedido").
	SetActivePedido(phone string, pedidoID int)
	// MarcarFueraDeCobertura deja constancia de que la UBICACIÓN del cliente se verificó por
	// coordenadas y cayó fuera de zona. Es la prueba de que una negativa de cobertura es
	// legítima; sin ella, cualquier "no llegamos" del modelo es una deducción por el nombre
	// de un lugar y no puede salir.
	MarcarFueraDeCobertura(phone string)
	// FueraDeCoberturaVerificado dice si a este cliente ya se le rechazó la zona por
	// coordenadas en esta conversación. Se limpia al compartir una ubicación nueva (puede
	// haberse movido) y al empezar una sesión nueva.
	FueraDeCoberturaVerificado(phone string) bool
	// LimpiarFueraDeCobertura olvida ese rechazo (ubicación nueva o sesión nueva).
	LimpiarFueraDeCobertura(phone string)
	// SetSectorCubierto guarda el SECTOR que devolvió la geocerca cuando la ubicación del
	// cliente SÍ tiene cobertura ("TOTORACOCHA"). Es el dato que permite confirmárselo por su
	// nombre en vez de pasar de largo al resto del pedido.
	SetSectorCubierto(phone, sector string)
	// SectorCubierto devuelve ese sector (vacío si no se ha verificado ninguna ubicación).
	SectorCubierto(phone string) string
	// LimpiarSectorCubierto lo olvida (ubicación nueva sin verificar, o sesión nueva).
	LimpiarSectorCubierto(phone string)
	// SetBienvenidaPendiente guarda la presentación del bot para que viaje DENTRO del primer
	// mensaje del turno en vez de salir como un WhatsApp aparte (pedido del dueño, 02/10).
	//
	// NO se guarda en el historial del modelo A PROPÓSITO: el primer intento lo hizo con
	// AppendModel y el modelo copió el párrafo (6 clientes con la bienvenida duplicada) además de
	// perder su lastMenuText y volver a preguntar datos ya dados. Ver bienvenidaunida.go.
	SetBienvenidaPendiente(phone, texto string)
	// BienvenidaPendiente devuelve esa presentación (vacía si no hay ninguna por entregar).
	BienvenidaPendiente(phone string) string
	// LimpiarBienvenidaPendiente la consume: la presentación es de UN mensaje, no de cada uno.
	LimpiarBienvenidaPendiente(phone string)
	// MarcarInvitacionApp anota cuándo se le invitó a descargar la app (en el aviso de entrega).
	// Durable: la invitación sale como mucho una vez cada 30 días y eso tiene que sobrevivir a un
	// reinicio del bot, o se le repetiría al cliente en cada entrega.
	MarcarInvitacionApp(phone string, cuando time.Time)
	// UltimaInvitacionApp devuelve cuándo se le invitó por última vez (ok=false si nunca).
	UltimaInvitacionApp(phone string) (time.Time, bool)
	// MarcarYaSePresento deja constancia de que el código se presentó en ESTE turno. Es el dato
	// que usa el candado del doble saludo, y vive aparte del historial del modelo justamente para
	// no contaminar su memoria de trabajo.
	MarcarYaSePresento(phone string)
	// YaSePresento dice si el código se presentó en este turno (lo consulta el candado).
	YaSePresento(phone string) bool
	// LimpiarYaSePresento olvida la marca: vale para un turno, no para la conversación entera.
	LimpiarYaSePresento(phone string)
	// SetSeguimientoActivo guarda el enlace de seguimiento del pedido activo. Va junto al pedido
	// y muere con él: al cancelarse o entregarse, ClearActivePedido lo borra.
	SetSeguimientoActivo(phone, url string)
	// GetSeguimientoActivo devuelve el enlace VIGENTE del cliente ("" si su pedido ya no vive).
	// Es la verdad contra la que se comprueba cualquier enlace que el modelo quiera enviar: uno
	// que no coincida es de un pedido muerto y no puede salir.
	GetSeguimientoActivo(phone string) string
	// GetActivePedido devuelve el id del pedido activo del cliente (ok=false si no hay).
	GetActivePedido(phone string) (int, bool)
	// ActivePedidoDesde dice cuánto tiempo lleva marcado como activo el pedido del cliente
	// (0 si no hay). Sirve para detectar pedidos huérfanos: el backend avisa cuando se entrega
	// o se cancela, pero si ese aviso se pierde el pedido quedaría activo para siempre.
	ActivePedidoDesde(phone string) time.Duration
	// ClearActivePedido elimina el pedido activo (tras cancelarlo o entregarlo).
	ClearActivePedido(phone string)
	// SetPendingWait guarda un pedido que no encontró conductor y quedó esperando (el cliente
	// eligió esperar). Sirve para reintentar la asignación durante ~5 min.
	SetPendingWait(phone string, w PendingWait)
	// GetPendingWait devuelve el pedido en espera de conductor (ok=false si no hay).
	GetPendingWait(phone string) (PendingWait, bool)
	// ClearPendingWait elimina el pedido en espera (al asignarse, cancelar o expirar).
	ClearPendingWait(phone string)
	// PendingWaits devuelve las esperas guardadas (teléfono -> espera) que se tocaron dentro de
	// `max`. Al arrancar, el bot las RETOMA: un reinicio (cada deploy) no puede dejar a un cliente
	// esperando un aviso que nadie le va a mandar (Jessi, 12/10).
	PendingWaits(max time.Duration) map[string]PendingWait

	// --- Auditoría de conversaciones (durable, para revisar/gestionar desde la web) ---
	// LogMessage añade una línea al registro de auditoría. NO la borra ClearHistory ni el TTL
	// corto del historial del bot; se conserva según la retención configurada (AUDIT_LOG_DAYS).
	LogMessage(phone, role, content string)
	// GetConversation devuelve las últimas `limit` líneas de auditoría de un chat (orden cronológico).
	GetConversation(phone string, limit int) []LoggedMessage
	// ListConversations lista los chats recientes con su último mensaje y modo.
	ListConversations(limit int) []ConversationSummary
	// ListScheduled lista las entregas agendadas (para verlas en el panel de Pedidos).
	// estado vacío = todas; si no, filtra por ese estado.
	ListScheduled(estado string, limit int) []ScheduledOrder
	// CancelScheduled BORRA las entregas agendadas de un cliente que aún no se cumplieron.
	// Devuelve cuántas se eliminaron.
	CancelScheduled(phone string) int
	// GetChatMode devuelve el modo del chat ("bot" por defecto).
	GetChatMode(phone string) string
	// SetChatMode fija el modo del chat ("bot" o "human").
	SetChatMode(phone, mode string)
	// SetAgenteHasta deja el chat en manos del AGENTE del backend hasta ese instante (epoch, 24/12): lo que
	// escriba el cliente se le pasa al backend en vez de contestarlo el bot. 0 lo suelta.
	SetAgenteHasta(phone string, hasta int64)
	// AgenteHasta devuelve hasta cuándo el chat está en manos del agente (0 si no lo está).
	AgenteHasta(phone string) int64
	// MarcarChatLeido deja constancia de que alguien abrio este chat en el panel ahora.
	MarcarChatLeido(phone string)

	// --- Pedidos PROGRAMADOS (entregas agendadas fuera de horario) ---
	// CreateScheduled guarda una entrega programada (estado pendiente). Devuelve su id (0 si falló).
	CreateScheduled(s ScheduledOrder) int64
	// DueScheduled devuelve los programados PENDIENTES cuya hora ya llegó.
	DueScheduled(now int64) []ScheduledOrder
	// SetPerfilWhatsApp guarda SOLO el nombre del perfil de WhatsApp, sin tocar la cédula ni el
	// nombre legal. Se llama en cada mensaje: el cliente puede cambiar su perfil cuando quiera.
	SetPerfilWhatsApp(phone, nombre string)
	// GetConfirmingSchedule devuelve el programado EN CONFIRMACIÓN de un cliente (si hay).
	GetConfirmingSchedule(phone string) (ScheduledOrder, bool)
	// TieneProgramacionViva dice si el cliente ya tiene una entrega agendada que aún va a
	// ocurrir (pendiente o en confirmación). Lo usa el candado del fantasma para no "rescatar"
	// una programación que ya existe.
	TieneProgramacionViva(phone string) bool
	// CerrarProgramadoEnEspera cierra la entrega agendada que quedo buscando repartidor: pasa a
	// confirmado si se asigno, o a sin_repartidor si se agotaron los 5 minutos. Sin esto el panel
	// se queda diciendo "buscando" para siempre. No hace nada si el cliente no venia de una
	// entrega agendada, que es el caso del pedido normal.
	CerrarProgramadoEnEspera(phone string, asignado bool)
	// SetScheduledEstado cambia el estado de un programado.
	SetScheduledEstado(id int64, estado string)
	// MarkConfirmSent marca que ya se le escribió al cliente (estado confirmando + timestamp).
	MarkConfirmSent(id int64, ts int64)
	// ExpireConfirming expira los "confirmando" cuyo aviso se envió antes de `olderThan` (unix).
	ExpireConfirming(olderThan int64)
	// LastClientMessageAt devuelve cuándo escribió el CLIENTE por última vez (ventana de 24h
	// de WhatsApp; sale del message_log, no de la actividad del panel).
	LastClientMessageAt(phone string) (int64, bool)
	// CountScheduled cuenta los programados en un estado (para el tablero de control).
	CountScheduled(estado string) int

	// --- Tickets de soporte (escalaciones; durables, se gestionan desde la web) ---
	// CreateTicket crea un ticket ABIERTO y devuelve su id (0 si falló).
	CreateTicket(phone, motivo, resumen string) int64
	// ListTickets lista tickets por estado ("abierto", "cerrado" o "" = todos), recientes primero.
	ListTickets(estado string, limit int) []Ticket
	// CloseTicket cierra un ticket con su solución. Devuelve false si no existe o ya está cerrado.
	CloseTicket(id int64, solucion string) bool

	// --- Hilos de Telegram (grupo de alertas del test productivo) ---
	// GetTelegramThread devuelve el hilo ya abierto para ese cliente (0, false si no hay).
	GetTelegramThread(phone string) (int64, bool)
	// SetTelegramThread guarda el hilo recién creado para reusarlo en los próximos avisos.
	SetTelegramThread(phone string, threadID int64)
	// MarcarAvisoSondeo registra que ya se avisó un posible sondeo y devuelve true SOLO la
	// primera vez de la sesión (mismo criterio que MarcarAvisoInicio).
	MarcarAvisoSondeo(phone string, ventana time.Duration) bool
	// MarcarAvisoInicio registra que ya se avisó el inicio de conversación y devuelve true SOLO
	// la primera vez de la sesión: si el último aviso fue hace menos de `ventana`, devuelve false.
	// Así el grupo recibe un aviso por sesión y no uno por mensaje.
	MarcarAvisoInicio(phone string, ventana time.Duration) bool

	// --- Tarjeta de estado del cliente en Telegram (un mensaje que se va editando) ---
	// GetTarjetaEstado devuelve el mensaje de estado vivo de ese cliente (ok=false si no hay).
	GetTarjetaEstado(phone string) (TarjetaEstado, bool)
	// SetTarjetaEstado guarda (o actualiza) la tarjeta de estado del cliente.
	SetTarjetaEstado(phone string, t TarjetaEstado)
	// ClearTarjetaEstado la olvida: la próxima conversación abre una tarjeta nueva en vez de
	// seguir editando la del pedido anterior.
	ClearTarjetaEstado(phone string)

	// --- Menú de horas para programar la entrega ---
	// SetEligiendoHora marca que se le mandó al cliente el menú de horas y se espera su elección.
	SetEligiendoHora(phone string)
	// EligiendoHora dice si está pendiente esa elección. Es lo que permite resolver el botón en
	// código: sin el estado, una hora suelta en mitad de otra conversación se tomaría como la
	// elección de una entrega.
	EligiendoHora(phone string) bool
	// ClearEligiendoHora quita esa espera (eligió, pidió otra hora, o el ciclo se cerró).
	ClearEligiendoHora(phone string)
}

// Etapas de la tarjeta de estado, en el orden en que avanzan. El número importa: una etapa nunca
// puede RETROCEDER (ver TarjetaEstado.Avanza), porque un aviso que va de "Entregado" a "Escribió"
// haría dudar de todos los demás.
const (
	EtapaEscribio   = 1 // el cliente inició conversación
	EtapaPidioGas   = 2 // ya eligió color y cantidad: la intención es real
	EtapaRegistrado = 3 // el pedido existe en el backend
	EtapaEntregado  = 4 // el backend avisó que se entregó
	EtapaCancelado  = 5 // el cliente lo canceló (final alternativo, no un retroceso)
)

// TarjetaEstado es el mensaje ÚNICO por cliente que el grupo de Telegram ve avanzar:
// "Escribió → Pidió gas → Registrado #942 → Entregado ✅".
//
// POR QUÉ UN MENSAJE QUE SE EDITA Y NO CUATRO MENSAJES NUEVOS. Cuatro avisos por cliente, por
// muchos clientes, vuelven el grupo ilegible — y un grupo que nadie lee es PEOR que no tener
// avisos, porque da falsa sensación de vigilancia. Un mensaje que avanza se entiende de un
// vistazo y deja el historial del cliente en una sola línea de tiempo.
type TarjetaEstado struct {
	// MessageID es el mensaje de Telegram que se edita. 0 si todavía no se pudo crear.
	MessageID int64 `json:"message_id"`
	// ThreadID es el hilo del cliente donde vive la tarjeta.
	ThreadID int64 `json:"thread_id"`
	// Etapa es la última alcanzada (una de las constantes Etapa*).
	Etapa int `json:"etapa"`
	// Detalle es lo que se sabe del pedido para mostrarlo en la tarjeta ("2 x GAS 15KG BLANCO").
	Detalle string `json:"detalle"`
	// PedidoID es el pedido al que se refiere (0 si aún no hay).
	PedidoID int `json:"pedido_id"`
	// Error es el último problema que se le avisó al grupo sobre este cliente ("" si ninguno). No
	// reemplaza la etapa: un pedido puede estar registrado Y haber tenido un fallo que alguien
	// debe mirar.
	Error string `json:"error"`
}

// Avanza dice si `nueva` es una etapa posterior a la actual. Sirve para no retroceder: los avisos
// llegan de goroutines distintas (el webhook, el reintento de repartidor, el aviso de entrega del
// backend) y pueden desordenarse. Una tarjeta que vuelve de "Entregado" a "Pidió gas" hace que el
// grupo desconfíe de todas las demás.
func (t TarjetaEstado) Avanza(nueva int) bool {
	return nueva > t.Etapa
}

// turn es la forma serializable de un turno de conversación. Se usa para persistir
// en Redis de forma compacta y legible (role + texto), y se reconstruye a genai.Content
// al leer. El historial que guardamos es siempre texto (user/model), sin function calls.
type turn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

func (t turn) toContent() *genai.Content {
	return &genai.Content{Role: t.Role, Parts: []*genai.Part{{Text: t.Text}}}
}

package conversation

import (
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"
)

// memStore es la implementación en memoria de Store.
// NOTA: se pierde al reiniciar y no sirve con múltiples instancias; para eso está redisStore.
type memStore struct {
	agenteHasta        map[string]int64 // chats en manos del agente del backend (24/12)
	mu                 sync.Mutex
	chatLeido          map[string]int64
	direccionTexto     map[string]string
	esperandoDireccion map[string][]ItemPedido
	seguimiento        map[string]string    // enlace de seguimiento del pedido ACTIVO
	fueraCobertura     map[string]bool      // su ubicación se verificó y cayó fuera de zona
	sectorCubierto     map[string]string    // sector que devolvió la geocerca cuando SÍ hay cobertura
	bienvenidaPend     map[string]string    // presentación por entregar DENTRO del 1er mensaje
	invitacionApp      map[string]time.Time // última invitación a descargar la app
	yaSePresento       map[string]bool      // el código se presentó en este turno (candado del saludo)
	data               map[string][]*genai.Content
	locations          map[string]Location
	accounts           map[string]Account
	profiles           map[string]Profile
	lastOrders         map[string]LastOrder
	lastActivity       map[string]time.Time
	orderDrafts        map[string]OrderDraft
	pendingVerif       map[string]Account                 // pending OTP verification accounts
	pedidoEnCurso      map[string]PedidoEnCurso           // ficha del pedido que se está armando
	pendingColorSwap   map[string]PendingColorSwap        // oferta de cambio de color sin responder
	pendingGuardarUbic map[string]PendingGuardarUbicacion // oferta de nombrar la ubicación
	consentimiento     map[string]Consentimiento          // respuesta a las políticas de datos
	consentPendiente   map[string]time.Time               // se le mandó el menú y no ha respondido (caduca)
	tarjetaEstado      map[string]TarjetaEstado           // tarjeta de Telegram que se va editando
	eligiendoHora      map[string]bool                    // se le mandó el menú de horas y no ha elegido
	pendingRating      map[string]PendingRating           // pedidos entregados por calificar
	pendingRatingAt    map[string]time.Time               // cuándo se creó cada pendiente (para RatingTTL)
	pendingDelivery    map[string]PendingDeliveryCheck    // pedidos manuales por confirmar entrega
	orderPhone         map[int]string                     // pedido_id -> teléfono de WhatsApp con el que se hizo
	activePedido       map[string]int
	activePedidoAt     map[string]time.Time       // cuándo se marcó activo (para detectar huérfanos)             // teléfono -> id del pedido activo (para cancelar)
	pendingWait        map[string]PendingWait     // teléfono -> pedido esperando conductor (reintento 5 min)
	messageLog         map[string][]LoggedMessage // teléfono -> auditoría de la conversación
	chatMode           map[string]string          // teléfono -> "bot" | "human"
	tickets            []Ticket                   // tickets de soporte (escalaciones)
	nextTicketID       int64
	scheduled          []ScheduledOrder // entregas programadas (fuera de horario)
	nextSchedID        int64
	tgThreads          map[string]int64     // teléfono -> hilo de Telegram (grupo de alertas)
	tgAvisado          map[string]time.Time // teléfono -> último aviso de inicio de conversación
	tgSondeo           map[string]time.Time // teléfono -> último aviso de posible sondeo
}

// NewMemStore crea un almacén en memoria vacío.
func NewMemStore() Store {
	return &memStore{
		data:               make(map[string][]*genai.Content),
		locations:          make(map[string]Location),
		accounts:           make(map[string]Account),
		profiles:           make(map[string]Profile),
		lastOrders:         make(map[string]LastOrder),
		lastActivity:       make(map[string]time.Time),
		orderDrafts:        make(map[string]OrderDraft),
		pendingVerif:       make(map[string]Account),
		pedidoEnCurso:      make(map[string]PedidoEnCurso),
		pendingColorSwap:   make(map[string]PendingColorSwap),
		pendingGuardarUbic: make(map[string]PendingGuardarUbicacion),
		consentimiento:     make(map[string]Consentimiento),
		consentPendiente:   make(map[string]time.Time),
		tarjetaEstado:      make(map[string]TarjetaEstado),
		eligiendoHora:      make(map[string]bool),
		pendingRating:      make(map[string]PendingRating),
		pendingRatingAt:    make(map[string]time.Time),
		pendingDelivery:    make(map[string]PendingDeliveryCheck),
		orderPhone:         make(map[int]string),
		activePedido:       make(map[string]int),
		activePedidoAt:     make(map[string]time.Time),
		pendingWait:        make(map[string]PendingWait),
		messageLog:         make(map[string][]LoggedMessage),
		chatMode:           make(map[string]string),
		tgThreads:          make(map[string]int64),
		tgAvisado:          make(map[string]time.Time),
		tgSondeo:           make(map[string]time.Time),
	}
}

// --- Hilos de Telegram ---

func (s *memStore) GetTelegramThread(phone string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.tgThreads[phone]
	return id, ok && id > 0
}

func (s *memStore) SetTelegramThread(phone string, threadID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tgThreads[phone] = threadID
}

// MarcarAvisoInicio devuelve true solo si toca avisar (no se avisó dentro de `ventana`).
func (s *memStore) MarcarAvisoInicio(phone string, ventana time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.tgAvisado[phone]; ok && time.Since(last) < ventana {
		return false
	}
	s.tgAvisado[phone] = time.Now()
	return true
}

func (s *memStore) LogMessage(phone, role, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messageLog[phone] = append(s.messageLog[phone], LoggedMessage{Role: role, Content: content, CreatedAt: time.Now().Unix()})
}

func (s *memStore) GetConversation(phone string, limit int) []LoggedMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.messageLog[phone]
	if limit > 0 && len(src) > limit {
		src = src[len(src)-limit:]
	}
	out := make([]LoggedMessage, len(src))
	copy(out, src)
	return out
}

func (s *memStore) ListConversations(limit int) []ConversationSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ConversationSummary
	for phone, msgs := range s.messageLog {
		if len(msgs) == 0 {
			continue
		}
		last := msgs[len(msgs)-1]
		mode := s.chatMode[phone]
		if mode == "" {
			mode = ChatModeBot
		}
		out = append(out, ConversationSummary{
			Phone: phone, Mode: mode, LastMessage: last.Content, LastAt: last.CreatedAt, LastRole: last.Role,
		})
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (s *memStore) CreateScheduled(o ScheduledOrder) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSchedID++
	o.ID = s.nextSchedID
	o.Estado = SchedulePendiente
	o.CreatedAt = time.Now().Unix()
	s.scheduled = append(s.scheduled, o)
	return o.ID
}

// ListScheduled lista las entregas agendadas (equivalente en memoria del store sqlite).
func (s *memStore) ListScheduled(estado string, limit int) []ScheduledOrder {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 200
	}
	var out []ScheduledOrder
	for _, o := range s.scheduled {
		if estado != "" && o.Estado != estado {
			continue
		}
		out = append(out, o)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// CancelScheduled borra las agendadas pendientes del cliente (equivalente en memoria).
func (s *memStore) CancelScheduled(phone string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var quedan []ScheduledOrder
	n := 0
	for _, o := range s.scheduled {
		if o.Phone == phone && (o.Estado == SchedulePendiente || o.Estado == ScheduleConfirmando) {
			n++
			continue
		}
		quedan = append(quedan, o)
	}
	s.scheduled = quedan
	return n
}

func (s *memStore) DueScheduled(now int64) []ScheduledOrder {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ScheduledOrder
	for _, o := range s.scheduled {
		if o.Estado == SchedulePendiente && o.HoraPropuesta <= now {
			out = append(out, o)
		}
	}
	return out
}

func (s *memStore) GetConfirmingSchedule(phone string) (ScheduledOrder, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.scheduled) - 1; i >= 0; i-- {
		if s.scheduled[i].Phone == phone && s.scheduled[i].Estado == ScheduleConfirmando {
			return s.scheduled[i], true
		}
	}
	return ScheduledOrder{}, false
}

func (s *memStore) TieneProgramacionViva(phone string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.scheduled {
		if o.Phone == phone && (o.Estado == SchedulePendiente || o.Estado == ScheduleConfirmando) {
			return true
		}
	}
	return false
}

func (s *memStore) SetScheduledEstado(id int64, estado string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.scheduled {
		if s.scheduled[i].ID == id {
			s.scheduled[i].Estado = estado
		}
	}
}

// ForzarUltimaActividad envejece el último mensaje del cliente. Solo lo usan las pruebas, para
// simular al que vuelve horas después sin tener que esperarlas (mismo criterio y mismo patrón que
// ForzarFechaUbicacion).
func (s *memStore) ForzarUltimaActividad(phone string, cuando time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActivity[phone] = cuando
}

// ForzarEsperaPDP envejece la espera del menú de protección de datos. Solo lo usan las pruebas,
// para comprobar que caduca sin tener que esperar un día entero (ver VidaEsperaPDP).
func (s *memStore) ForzarEsperaPDP(phone string, cuando time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consentPendiente[phone] = cuando
}

// ForzarFechaUbicacion envejece una ubicacion. Solo lo usan las pruebas, para poder simular
// al cliente que pidio en la mañana y vuelve en la tarde sin esperar seis horas.
func (s *memStore) ForzarFechaUbicacion(phone string, cuando time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if loc, ok := s.locations[phone]; ok {
		loc.UpdatedAt = cuando.Unix()
		s.locations[phone] = loc
	}
}

func (s *memStore) ClearLocation(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.locations, phone)
	delete(s.direccionTexto, phone)
}

func (s *memStore) SetDireccionTexto(phone, direccion string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.direccionTexto == nil {
		s.direccionTexto = map[string]string{}
	}
	s.direccionTexto[phone] = direccion
}

func (s *memStore) GetDireccionTexto(phone string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.direccionTexto[phone]
	return d, ok && d != ""
}

func (s *memStore) SetPedidoEsperandoDireccion(phone string, items []ItemPedido) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.esperandoDireccion == nil {
		s.esperandoDireccion = map[string][]ItemPedido{}
	}
	s.esperandoDireccion[phone] = append([]ItemPedido(nil), items...)
}

func (s *memStore) GetPedidoEsperandoDireccion(phone string) ([]ItemPedido, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.esperandoDireccion[phone]
	return append([]ItemPedido(nil), d...), ok
}

func (s *memStore) ClearPedidoEsperandoDireccion(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.esperandoDireccion, phone)
}

func (s *memStore) MarcarChatLeido(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.chatLeido == nil {
		s.chatLeido = map[string]int64{}
	}
	s.chatLeido[phone] = time.Now().Unix()
}

func (s *memStore) CerrarProgramadoEnEspera(phone string, asignado bool) {
	estado := ScheduleSinRepartidor
	if asignado {
		estado = ScheduleConfirmado
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.scheduled {
		if s.scheduled[i].Phone == phone && s.scheduled[i].Estado == ScheduleEnEspera {
			s.scheduled[i].Estado = estado
		}
	}
}

func (s *memStore) MarkConfirmSent(id int64, ts int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.scheduled {
		if s.scheduled[i].ID == id {
			s.scheduled[i].Estado = ScheduleConfirmando
			s.scheduled[i].ConfirmSentAt = ts
		}
	}
}

func (s *memStore) ExpireConfirming(olderThan int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.scheduled {
		if s.scheduled[i].Estado == ScheduleConfirmando && s.scheduled[i].ConfirmSentAt < olderThan {
			s.scheduled[i].Estado = ScheduleExpirado
		}
	}
}

func (s *memStore) LastClientMessageAt(phone string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	msgs := s.messageLog[phone]
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].CreatedAt, true
		}
	}
	return 0, false
}

func (s *memStore) CountScheduled(estado string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, o := range s.scheduled {
		if o.Estado == estado {
			n++
		}
	}
	return n
}

func (s *memStore) CreateTicket(phone, motivo, resumen string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextTicketID++
	t := Ticket{ID: s.nextTicketID, Phone: phone, Motivo: motivo, Resumen: resumen,
		Estado: TicketAbierto, CreatedAt: time.Now().Unix()}
	s.tickets = append(s.tickets, t)
	return t.ID
}

func (s *memStore) GetOpenTicket(phone, motivo string) (Ticket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.tickets) - 1; i >= 0; i-- { // del más reciente al más viejo
		t := s.tickets[i]
		if t.Phone == phone && t.Motivo == motivo && t.Estado == TicketAbierto {
			return t, true
		}
	}
	return Ticket{}, false
}

func (s *memStore) ListTickets(estado string, limit int) []Ticket {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Ticket
	for i := len(s.tickets) - 1; i >= 0; i-- {
		t := s.tickets[i]
		if estado == TicketAbierto || estado == TicketCerrado {
			if t.Estado != estado {
				continue
			}
		}
		out = append(out, t)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (s *memStore) CloseTicket(id int64, solucion string) bool {
	// Mismo criterio que sqlite: sin decir qué se hizo, el ticket no se cierra. Los dos backends
	// tienen que comportarse igual o los tests en memoria dejan pasar lo que prod rechaza.
	if strings.TrimSpace(solucion) == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.tickets {
		if s.tickets[i].ID == id && s.tickets[i].Estado == TicketAbierto {
			s.tickets[i].Estado = TicketCerrado
			s.tickets[i].Solucion = solucion
			s.tickets[i].ClosedAt = time.Now().Unix()
			return true
		}
	}
	return false
}

func (s *memStore) GetChatMode(phone string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.chatMode[phone]; m != "" {
		return m
	}
	return ChatModeBot
}

func (s *memStore) SetChatMode(phone, mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mode != ChatModeHuman {
		mode = ChatModeBot
	}
	s.chatMode[phone] = mode
}

func (s *memStore) SetAgenteHasta(phone string, hasta int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agenteHasta == nil {
		s.agenteHasta = map[string]int64{}
	}
	s.agenteHasta[phone] = hasta
}

func (s *memStore) AgenteHasta(phone string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agenteHasta[phone]
}

func (s *memStore) History(phone string) []*genai.Content {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.data[phone]
	out := make([]*genai.Content, len(src))
	copy(out, src)
	return out
}

func (s *memStore) appendContent(phone string, c *genai.Content) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := append(s.data[phone], c)
	if len(h) > maxTurns {
		h = h[len(h)-maxTurns:]
	}
	s.data[phone] = h
}

func (s *memStore) AppendUser(phone, text string) {
	s.appendContent(phone, turn{Role: "user", Text: text}.toContent())
}

func (s *memStore) AppendModel(phone, text string) {
	s.appendContent(phone, turn{Role: "model", Text: text}.toContent())
}

func (s *memStore) SetLocation(phone string, lat, lng float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// La fecha es obligatoria: sin ella toda ubicacion parece vieja y el bot pediria
	// confirmacion de direccion incluso al cliente que acaba de mandar su pin.
	s.locations[phone] = Location{Latitude: lat, Longitude: lng, UpdatedAt: time.Now().Unix()}
}

func (s *memStore) GetLocation(phone string) (Location, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	loc, ok := s.locations[phone]
	return loc, ok
}

func (s *memStore) SetAccount(phone string, account Account) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts[phone] = account
}

func (s *memStore) GetAccount(phone string) (Account, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account, ok := s.accounts[phone]
	return account, ok
}

func (s *memStore) SetProfile(phone string, profile Profile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profiles[phone] = profile
}

func (s *memStore) SetPerfilWhatsApp(phone, nombre string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.profiles[phone]
	p.PerfilWhatsApp = nombre
	s.profiles[phone] = p
}

func (s *memStore) ClearHistory(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, phone)
}

func (s *memStore) GetProfile(phone string) (Profile, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, ok := s.profiles[phone]
	return profile, ok
}

func (s *memStore) SetLastOrder(phone string, order LastOrder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastOrders[phone] = order
}

func (s *memStore) GetLastOrder(phone string) (LastOrder, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	order, ok := s.lastOrders[phone]
	return order, ok
}

func (s *memStore) LastActivity(phone string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.lastActivity[phone]
	return t, ok
}

func (s *memStore) TouchActivity(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActivity[phone] = time.Now()
}

func (s *memStore) SetOrderDraft(phone string, draft OrderDraft) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.orderDrafts[phone] = draft
}

func (s *memStore) GetOrderDraft(phone string) (OrderDraft, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	draft, ok := s.orderDrafts[phone]
	return draft, ok
}

func (s *memStore) ClearOrderDraft(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.orderDrafts, phone)
}

func (s *memStore) SetPendingVerification(phone string, account Account) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingVerif[phone] = account
}

func (s *memStore) GetPendingVerification(phone string) (Account, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account, ok := s.pendingVerif[phone]
	return account, ok
}

func (s *memStore) ClearPendingVerification(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingVerif, phone)
}

func (s *memStore) SetPendingColorSwap(phone string, sw PendingColorSwap) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingColorSwap[phone] = sw
}

func (s *memStore) GetPendingColorSwap(phone string) (PendingColorSwap, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sw, ok := s.pendingColorSwap[phone]
	return sw, ok
}

func (s *memStore) ClearPendingColorSwap(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingColorSwap, phone)
}

func (s *memStore) SetPendingGuardarUbicacion(phone string, p PendingGuardarUbicacion) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingGuardarUbic[phone] = p
}

func (s *memStore) GetPendingGuardarUbicacion(phone string) (PendingGuardarUbicacion, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pendingGuardarUbic[phone]
	return p, ok
}

func (s *memStore) ClearPendingGuardarUbicacion(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingGuardarUbic, phone)
}

// --- Consentimiento de protección de datos ---

func (s *memStore) SetConsentimiento(phone string, c Consentimiento) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Fecha.IsZero() {
		c.Fecha = time.Now()
	}
	s.consentimiento[phone] = c
}

func (s *memStore) GetConsentimiento(phone string) (Consentimiento, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.consentimiento[phone]
	return c, ok
}

func (s *memStore) SetConsentimientoPendiente(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consentPendiente[phone] = time.Now()
}

func (s *memStore) ConsentimientoPendiente(phone string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	desde, hay := s.consentPendiente[phone]
	if !hay {
		return false
	}
	// CADUCIDAD: la espera bloquea al cliente, así que no puede durar para siempre (ver
	// VidaEsperaPDP). Mismo comportamiento que en SQLite: los dos backends tienen que coincidir.
	if time.Since(desde) > VidaEsperaPDP {
		delete(s.consentPendiente, phone)
		return false
	}
	return true
}

func (s *memStore) ClearConsentimientoPendiente(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.consentPendiente, phone)
}

// --- Tarjeta de estado en Telegram ---

func (s *memStore) GetTarjetaEstado(phone string) (TarjetaEstado, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tarjetaEstado[phone]
	return t, ok
}

func (s *memStore) SetTarjetaEstado(phone string, t TarjetaEstado) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tarjetaEstado[phone] = t
}

func (s *memStore) ClearTarjetaEstado(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tarjetaEstado, phone)
}

// --- Menú de horas para programar ---

func (s *memStore) SetEligiendoHora(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eligiendoHora[phone] = true
}

func (s *memStore) EligiendoHora(phone string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eligiendoHora[phone]
}

func (s *memStore) ClearEligiendoHora(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.eligiendoHora, phone)
}

// --- Pedido en curso (ficha de lo que el cliente va eligiendo) ---

func (s *memStore) SetPedidoEnCurso(phone string, p PedidoEnCurso) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.UpdatedAt = time.Now()
	// Copia de las líneas, como hace SQLite al serializar: si no, quien guardó y el store comparten
	// el slice y un cambio posterior "se guarda solo" en memoria pero no en producción (08/10).
	p.Items = append([]ItemPedido(nil), p.Items...)
	s.pedidoEnCurso[phone] = p
}

func (s *memStore) GetPedidoEnCurso(phone string) (PedidoEnCurso, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pedidoEnCurso[phone]
	// Vive lo que la sesión (SessionGap): si el cliente vuelve horas después, el bot todavía
	// recuerda qué estaba pidiendo; pasado ese tiempo es una conversación nueva.
	if ok && time.Since(p.UpdatedAt) > SessionGap {
		delete(s.pedidoEnCurso, phone)
		return PedidoEnCurso{}, false
	}
	p.Items = append([]ItemPedido(nil), p.Items...)
	return p, ok
}

func (s *memStore) ClearPedidoEnCurso(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pedidoEnCurso, phone)
}

func (s *memStore) SetPendingRating(phone string, rating PendingRating) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingRating[phone] = rating
	s.pendingRatingAt[phone] = time.Now()
}

func (s *memStore) GetPendingRating(phone string) (PendingRating, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rating, ok := s.pendingRating[phone]
	// Caducidad (RatingTTL): un pendiente viejo se descarta.
	if ok && time.Since(s.pendingRatingAt[phone]) > RatingTTL {
		delete(s.pendingRating, phone)
		delete(s.pendingRatingAt, phone)
		return PendingRating{}, false
	}
	return rating, ok
}

func (s *memStore) ClearPendingRating(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingRating, phone)
	delete(s.pendingRatingAt, phone)
}

func (s *memStore) SetPendingDeliveryCheck(phone string, chk PendingDeliveryCheck) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingDelivery[phone] = chk
}

func (s *memStore) GetPendingDeliveryCheck(phone string) (PendingDeliveryCheck, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	chk, ok := s.pendingDelivery[phone]
	return chk, ok
}

func (s *memStore) ClearPendingDeliveryCheck(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingDelivery, phone)
}

func (s *memStore) PendingDeliveryChecks() map[string]PendingDeliveryCheck {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]PendingDeliveryCheck, len(s.pendingDelivery))
	for k, v := range s.pendingDelivery {
		out[k] = v
	}
	return out
}

func (s *memStore) SetOrderPhone(pedidoID int, phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.orderPhone[pedidoID] = phone
}

func (s *memStore) GetOrderPhone(pedidoID int) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	phone, ok := s.orderPhone[pedidoID]
	return phone, ok
}

func (s *memStore) SetActivePedido(phone string, pedidoID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Pedido NUEVO: el enlace del anterior deja de valer de inmediato. Si no se limpiara aquí,
	// un camino que marca el pedido sin guardar enlace (la espera de conductor, que asigna
	// minutos después) dejaría vigente el enlace del pedido viejo.
	if anterior, hay := s.activePedido[phone]; !hay || anterior != pedidoID {
		delete(s.seguimiento, phone)
	}
	s.activePedido[phone] = pedidoID
	s.activePedidoAt[phone] = time.Now()
}

func (s *memStore) MarcarFueraDeCobertura(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fueraCobertura == nil {
		s.fueraCobertura = map[string]bool{}
	}
	s.fueraCobertura[phone] = true
}

func (s *memStore) FueraDeCoberturaVerificado(phone string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fueraCobertura[phone]
}

func (s *memStore) LimpiarFueraDeCobertura(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.fueraCobertura, phone)
}

func (s *memStore) SetSectorCubierto(phone, sector string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sectorCubierto == nil {
		s.sectorCubierto = map[string]string{}
	}
	s.sectorCubierto[phone] = sector
}

func (s *memStore) SectorCubierto(phone string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sectorCubierto[phone]
}

func (s *memStore) LimpiarSectorCubierto(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sectorCubierto, phone)
}

func (s *memStore) SetBienvenidaPendiente(phone, texto string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bienvenidaPend == nil {
		s.bienvenidaPend = map[string]string{}
	}
	s.bienvenidaPend[phone] = texto
}

func (s *memStore) BienvenidaPendiente(phone string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bienvenidaPend[phone]
}

func (s *memStore) LimpiarBienvenidaPendiente(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bienvenidaPend, phone)
}

func (s *memStore) MarcarYaSePresento(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.yaSePresento == nil {
		s.yaSePresento = map[string]bool{}
	}
	s.yaSePresento[phone] = true
}

func (s *memStore) YaSePresento(phone string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.yaSePresento[phone]
}

func (s *memStore) LimpiarYaSePresento(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.yaSePresento, phone)
}

func (s *memStore) SetSeguimientoActivo(phone, url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seguimiento == nil {
		s.seguimiento = map[string]string{}
	}
	s.seguimiento[phone] = url
}

func (s *memStore) GetSeguimientoActivo(phone string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	// El enlace solo vale mientras el pedido viva: sin pedido activo no hay seguimiento que dar.
	if _, hay := s.activePedido[phone]; !hay {
		return ""
	}
	return s.seguimiento[phone]
}

func (s *memStore) GetActivePedido(phone string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.activePedido[phone]
	return id, ok
}

func (s *memStore) ActivePedidoDesde(phone string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	desde, ok := s.activePedidoAt[phone]
	if !ok {
		return 0
	}
	return time.Since(desde)
}

func (s *memStore) ClearActivePedido(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.activePedido, phone)
	delete(s.activePedidoAt, phone)
	// El enlace de seguimiento muere con el pedido: uno cancelado o entregado no se puede seguir.
	delete(s.seguimiento, phone)
}

func (s *memStore) SetPendingWait(phone string, w PendingWait) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingWait[phone] = w
}

func (s *memStore) GetPendingWait(phone string) (PendingWait, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.pendingWait[phone]
	return w, ok
}

// PendingWaits en memoria devuelve todas: este store no sobrevive a un reinicio, así que no hay
// esperas viejas que filtrar.
func (s *memStore) PendingWaits(_ time.Duration) map[string]PendingWait {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]PendingWait, len(s.pendingWait))
	for k, v := range s.pendingWait {
		out[k] = v
	}
	return out
}

func (s *memStore) ClearPendingWait(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingWait, phone)
}

func (s *memStore) MarcarAvisoSondeo(phone string, ventana time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.tgSondeo[phone]; ok && time.Since(last) < ventana {
		return false
	}
	s.tgSondeo[phone] = time.Now()
	return true
}

func (s *memStore) MarcarInvitacionApp(phone string, cuando time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invitacionApp == nil {
		s.invitacionApp = map[string]time.Time{}
	}
	s.invitacionApp[phone] = cuando
}

func (s *memStore) UltimaInvitacionApp(phone string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.invitacionApp[phone]
	return t, ok
}

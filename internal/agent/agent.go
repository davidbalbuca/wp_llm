// Package agent es el núcleo conversacional: Gemini + function calling
// (escalar_al_dueno, registrar_pedido). El system prompt tiene dos capas: instrucciones
// de comportamiento (estáticas, aquí) e "INFORMACIÓN DEL SERVICIO" (dinámica, traída del
// backend vía el paquete catalog: productos con colores/marcas, precios y formas de pago).
//
// El pedido entra por el MISMO flujo que la app móvil (georoutes/startOrder): el bot crea
// o recupera la cuenta del cliente, hace login (JWT), registra la dirección desde la
// ubicación de WhatsApp y crea el pedido. No hay un canal de pedidos paralelo.
package agent

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/genai"

	"wp-llm-gas/internal/llm"

	"wp-llm-gas/internal/catalog"
	"wp-llm-gas/internal/config"
	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
	"wp-llm-gas/internal/notify"
	"wp-llm-gas/internal/whatsapp"
)

const maxToolRounds = 5

// mensajeSinCobertura es la instrucción para el modelo cuando el pedido no se puede
// asignar por falta de repartidores/cobertura en la zona. Es una condición de negocio
// (no un error técnico): se comunica con claridad y la conversación se cierra cordialmente,
// SIN derivar al dueño y SIN reintentar en bucle.
const mensajeSinCobertura = "IMPORTANTE: En este momento no hay repartidores disponibles en la zona del " +
	"cliente, así que no se puede concretar el pedido automáticamente. Explícale con amabilidad que por " +
	"ahora no tenemos cobertura/repartidores en su ubicación, que agradecemos su interés y que puede " +
	"intentar más tarde. NO derives al dueño y NO le pidas de nuevo los datos ni la ubicación: cierra la " +
	"conversación de forma cordial."

// mensajeOfrecerEspera se devuelve cuando no hay conductor AHORA pero el pedido quedó guardado a
// la espera. El bot le ofrece al cliente esperar hasta ~5 min (se reintenta la asignación) o
// cancelar. NO se deriva al dueño ni se le vuelven a pedir datos.
const mensajeOfrecerEspera = "IMPORTANTE: En este momento no hay un repartidor disponible cerca, pero el " +
	"pedido quedó listo. Ofrécele al cliente ESPERAR usando la herramienta mostrar_menu con el cuerpo: " +
	"'Estamos buscando al chofer ideal para ti 🚚. Nuestro sistema puede tardar hasta 5 minutos en " +
	"conectar con el camión más cercano en tu zona. ¿Deseas esperar?' " +
	"y las opciones exactas [\"Esperar\", \"Programar\", \"Cancelar\"]. Si el cliente elige esperar, llama a " +
	"la herramienta esperar_conductor. Si elige PROGRAMAR, dile el horario de atención y pídele que ESCRIBA " +
	"la hora que prefiera (más tarde HOY o MAÑANA, dentro de ese horario y de las próximas 24 horas); NO le " +
	"ofrezcas horas como opciones ni uses mostrar_menu para eso. Luego llama a programar_entrega. " +
	"Si elige cancelar, llama a cancelar_espera. NO derives al dueño ni le pidas de nuevo los datos ni la " +
	"ubicación."

// mensajeBuscandoRepartidor se devuelve cuando no hay conductor en el acto y la busqueda la
// lleva el BACKEND (BOT_USAR_BUSQUEDA encendido). A diferencia de mensajeOfrecerEspera, aca NO se
// le pregunta nada al cliente todavia: el backend sigue buscando unos minutos y, si no encuentra a
// nadie, el bot le ofrece esperar recien entonces. Preguntarle antes de haber buscado es pedirle
// que decida sin informacion.
const mensajeBuscandoRepartidor = "IMPORTANTE: No hay un repartidor disponible en este instante, " +
	"pero el pedido quedó registrado y el sistema ya está buscando uno. Dile al cliente que " +
	"estamos buscando al repartidor más cercano y que le confirmas en pocos minutos, sin que él " +
	"tenga que hacer nada, y que si prefiere cancelar escriba \"cancelar\". NO le ofrezcas esperar " +
	"ni programar ahora: si la búsqueda no encuentra a nadie, el sistema le preguntará solo. NO " +
	"uses mostrar_menu. NO derives al dueño ni le pidas de nuevo los datos ni la ubicación."

// behaviorPrompt son las instrucciones de comportamiento del agente. Viven en un archivo
// de plantilla (contenido, no lógica) embebido en el binario, para editarlas sin tocar código.
//
//go:embed prompts/behavior.md
var behaviorPrompt string

// Agent orquesta las llamadas a Gemini y la ejecución de herramientas.
// Zona horaria de Ecuador continental (sin horario de verano).
var zonaEcuador = time.FixedZone("ECT", -5*3600)

type Agent struct {
	cfg config.Config
	// modelo es quien contesta: Gemini o Claude, segun LLM_PROVIDER. El bucle de abajo es
	// el mismo para los dos.
	modelo  llm.Provider
	store   conversation.Store
	catalog *catalog.Client
	gr      *georoutes.Client
	tools   []*genai.Tool
	// buscandoRepartidor marca qué clientes tienen YA una búsqueda de repartidor en curso
	// (teléfono -> true). Sin esto, cada "ok" o "dale" del cliente mientras espera abría otra
	// goroutine, y cada una podía crear su propio pedido en el backend.
	buscandoRepartidor sync.Map
	// esperasArrancadas cuenta cuántas veces se lanzó la búsqueda de repartidor. Es una señal
	// observable (atómica: se lee desde otra goroutine) para verificar en tests que aceptar
	// "Esperar" REALMENTE arranca la búsqueda y no solo se lo dice al cliente.
	esperasArrancadas atomic.Int64
	// chequeosArrancados cuenta cuántas goroutines de chequeo de entrega se lanzaron. Señal
	// observable (atómica) para verificar en tests que un pedido manual programa su chequeo.
	chequeosArrancados atomic.Int64
	// enviarMenu es quien manda el menú interactivo. En producción es nil y se usa
	// whatsapp.SendMenu (ver mandarMenu); los tests lo sustituyen para LEER el cuerpo que le
	// llega al cliente.
	//
	// Hace falta porque varios mensajes críticos son menús, y lo que importa no es lo que la
	// función devuelve sino el texto que el cliente ve: un test que solo mire el valor de retorno
	// pasa aunque el menú salga con otra cosa. Pasó con la dirección, que mostraba la calle sin
	// el nombre que el cliente le había puesto.
	enviarMenu func(from, cuerpo string, opciones []string) error
	// enviarTexto, lo mismo para un texto que sale sin turno del cliente (cambio_color.go). nil = WhatsApp.
	enviarTexto func(from, texto string) error
	// enviarBoton manda el mensaje con el botón del enlace para pedir; nil = whatsapp.SendBotonEnlace. Los tests lo
	// sustituyen (ver enlace_pedir.go).
	enviarBoton func(from, cuerpo, textoBoton, url string) error

	// reloj da la hora en Ecuador; nil = time.Now(). Existe para probar lo que depende de si
	// estamos en horario (el saludo de noche) sin esperar a que anochezca.
	reloj func() time.Time
	// avisosDeCasas: teléfono -> aviso pendiente de que se ordenaron sus direcciones repetidas ("tenías dos
	// Casa..."), que se antepone al próximo mensaje. eligiendoCasa: teléfono -> la pregunta "¿a cuál de tus Casa?"
	// esperando respuesta. Ver casasrepetidas.go.
	avisosDeCasas sync.Map
	eligiendoCasa sync.Map
}

// ahora es la hora en Ecuador (o la del reloj de la prueba).
func (a *Agent) ahora() time.Time {
	if a.reloj != nil {
		return a.reloj().In(zonaEcuador)
	}
	return time.Now().In(zonaEcuador)
}

// mandarMenu envía un menú interactivo por WhatsApp. Único camino: así los tests pueden leer el
// cuerpo que se le manda al cliente sustituyendo a.enviarMenu.
//
// Aquí se antepone también la confirmación de cobertura pendiente. Tiene que ser en este punto:
// cuando el turno acaba en menú, el TEXTO de la respuesta no se envía (el llamador solo muestra
// el menú), así que un candado que solo reescribiera el texto se perdería —y ese es justo el caso
// del 24/09, donde el bot contestó la ubicación del cliente con el menú de colores—. El cuerpo
// del menú sí llega, así que la confirmación viaja con él.
func (a *Agent) mandarMenu(from, cuerpo string, opciones []string) error {
	cuerpo = a.conCoberturaConfirmada(from, cuerpo)
	// La negativa de la app tambien, y por la misma razon que la cobertura: los cuatro
	// casos reales del 06/11 llegaron al cliente como CUERPO del menu de colores, asi que
	// un candado que solo mirara `reply` no los habria visto nunca.
	cuerpo = a.revisarNegativaDeApp(from, cuerpo)
	// Y la PRESENTACIÓN, por lo mismo: cuando el turno acaba en menú el texto de la respuesta no
	// sale, así que la bienvenida tiene que viajar en el cuerpo o se queda sin entregar. Va DESPUÉS
	// de la cobertura para que el orden sea "quién somos → tu zona → la pregunta".
	// Ver bienvenidaunida.go.
	cuerpo = a.conBienvenida(from, cuerpo)
	// Y el aviso de sus "Casa" repetidas, por lo mismo: si el turno acaba en menú, el texto no sale.
	cuerpo = a.conAvisoDeCasas(from, cuerpo)
	if a.enviarMenu != nil {
		return a.enviarMenu(from, cuerpo, opciones)
	}
	return whatsapp.SendMenu(a.cfg, from, cuerpo, opciones)
}

// turno agrupa el estado de UN mensaje de UN cliente: si se envió menú, qué pasó con el
// pedido, si se canceló/programó/escaló. Vive en el stack del turno y se pasa como
// parámetro; JAMÁS en el Agent, porque hay un solo *Agent (cmd/bot/main.go) y una
// goroutine por mensaje entrante: cuando esto vivía en el struct, el turno de un cliente
// borraba el del otro (ver internal/agent/carrera_test.go) y los candados de forzar.go
// decidían con datos de otra conversación.
type turno struct {
	// menuSent indica que en este turno la IA ya envió un MENÚ interactivo por WhatsApp
	// (vía la tool mostrar_menu); el llamador NO debe enviar además el texto de respuesta.
	menuSent bool
	// lastMenuText es la PREGUNTA del último menú enviado en este turno (cuerpo + opciones).
	// Se guarda en el historial como turno del modelo, porque el historial solo persiste TEXTO
	// (no function calls): sin esto los menús quedaban invisibles y el modelo, al no "recordar"
	// que ya preguntó (color/cantidad), volvía a mandar el mismo menú una y otra vez.
	lastMenuText string
	// ultimoPedido guarda QUE paso en el ultimo registrar_pedido de este turno. El texto que
	// esa funcion devuelve esta escrito para el modelo ("Ofrecele al cliente ESPERAR usando la
	// herramienta..."), no para el cliente, asi que el flujo determinista de confirmacion
	// (confirmacion.go) necesita el resultado en limpio y no adivinarlo del texto.
	ultimoPedido resultadoPedido
	// confirmandoAgendado: este registrar_pedido es el "sí" a una entrega AGENDADA
	// (confirmacion.go). Su hora ya se validó contra el horario al agendarla, así que la hora
	// actual no la vuelve a rechazar: el 14/11 alguien movió en el panel la apertura del sábado
	// entre que Pao agendó para las 07:00 y que confirmó, y el bot le contestó "inconveniente
	// técnico" a un pedido que él mismo le había aceptado.
	confirmandoAgendado bool
	// cancelo se pone en true si en este turno se ejecutó cancelar_pedido. Sirve para
	// el candado que fuerza la cancelación cuando el modelo la AFIRMA sin llamar a la herramienta.
	cancelo bool
	// programo se pone en true si en este turno se ejecutó programar_entrega. Sirve
	// para el candado que fuerza la programación cuando el modelo la afirma sin llamar la tool.
	programo bool
	// escalado marca que en este turno se derivó al dueño (tool o derivación en código).
	escalado bool
	// huboHerramienta marca que en este turno se ejecutó AL MENOS UNA herramienta QUE HIZO
	// ALGO. No sustituye a las banderas de arriba (que dicen CUÁL se ejecutó): sirve para la
	// invariante de turnocolgado.go, que solo necesita saber si el bot actuó o se limitó a
	// escribir. Se marca en runTool, el único punto por el que pasan todas las herramientas.
	huboHerramienta bool
	// sinEfecto lo levanta una herramienta que NO hizo nada y solo le devolvió una instrucción
	// al modelo ("falta la cédula", "el menú necesita 2 opciones", "no se pudo verificar").
	// Esos retornos son indistinguibles de que el modelo escriba texto: no avanzan la
	// conversación, así que no pueden desarmar la invariante del turno colgado. Sin esto, el
	// caso de Doris con el backend caído —el más probable— quedaba sin cubrir Y con apariencia
	// de estarlo. Lo lee y lo reinicia runTool en cada llamada.
	sinEfecto bool
}

// Resultado es lo que el llamador (cmd/bot) necesita saber de un turno. Antes lo consultaba
// con getters sobre el Agent compartido, que devolvían lo del último cliente atendido.
type Resultado struct {
	// Texto es la respuesta para el cliente. Vacío si se envió un menú interactivo.
	Texto string
	// MenuEnviado indica que la respuesta de este turno fue un menú (no hay que mandar texto).
	MenuEnviado bool
	// MenuTexto es la pregunta + opciones del menú, para auditar el chat.
	MenuTexto string
	// Escalo indica que este turno derivó al dueño.
	Escalo bool
}

// New crea un Agent con el cliente de Gemini y las herramientas declaradas.
func New(ctx context.Context, cfg config.Config, store conversation.Store, catalogClient *catalog.Client, grClient *georoutes.Client) (*Agent, error) {
	var modelo llm.Provider
	var err error
	switch cfg.LLMProvider {
	case "anthropic":
		modelo, err = llm.NewAnthropic(cfg.AnthropicAPIKey, cfg.AnthropicModel, cfg.AnthropicMaxTokens, cfg.AnthropicCacheTTL)
	default:
		modelo, err = llm.NewGemini(ctx, cfg.GoogleAPIKey, cfg.GeminiModel)
	}
	if err != nil {
		return nil, err
	}
	log.Printf("[llm] proveedor=%s modelo=%s", modelo.Nombre(), modelo.Modelo())

	escalar := &genai.FunctionDeclaration{
		Name: "escalar_al_dueno",
		Description: "Deriva la conversación al dueño del negocio enviándole un mensaje de WhatsApp. " +
			"Úsala cuando el cliente pida explícitamente hablar con una persona/dueño, o cuando " +
			"no puedas responder con la información disponible.",
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"motivo":  {Type: genai.TypeString, Description: "Por qué se deriva: pedido explícito del cliente o falta de información."},
				"resumen": {Type: genai.TypeString, Description: "Resumen breve de lo que necesita el cliente."},
			},
			Required: []string{"motivo", "resumen"},
		},
	}

	// registrar_pedido: las coordenadas NO son parámetros del modelo; se toman de la ubicación
	// que el cliente compartió por WhatsApp (las inyecta runTool), para no inventarlas. El bot
	// SIEMPRE usa esa ubicación (no hay direcciones guardadas ni menús de dirección). Solo se
	// necesita color + cantidad y, si es un cliente nuevo, su cédula + nombre.
	registrar := &genai.FunctionDeclaration{
		Name: "registrar_pedido",
		Description: "Registra un pedido de gas en el sistema (UN solo pedido, aunque lleve varios colores). " +
			"Úsala solo cuando ya tienes el color/marca y la cantidad de CADA cilindro, el cliente compartió su " +
			"ubicación de WhatsApp. NO hace falta su cédula: se registra por su número de WhatsApp. Si el cliente pide MÁS DE UN " +
			"color, llámala UNA sola vez con 'items'; NUNCA la llames dos veces para un mismo pedido. " +
			"No la uses para consultas; solo para concretar el pedido.",
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"identificacion":    {Type: genai.TypeString, Description: "OPCIONAL. Cédula del cliente SOLO si él la dio por su cuenta (p. ej. quiere factura con sus datos). NO la pidas."},
				"nombres_completos": {Type: genai.TypeString, Description: "OPCIONAL. El nombre que el cliente te dijo. Si no lo dijo se usa el de su WhatsApp; si ese no sirve como nombre, la herramienta te pedirá preguntárselo."},
				"color":             {Type: genai.TypeString, Description: "Color/marca del cilindro. Debe coincidir con uno de los colores de la INFORMACIÓN DEL SERVICIO. Para varios colores usa 'items' en su lugar."},
				"cantidad":          {Type: genai.TypeInteger, Description: "Cantidad de cilindros solicitados (del color de 'color')."},
				"items": {Type: genai.TypeArray, Description: "SOLO cuando el cliente pide MÁS DE UN color en el mismo pedido: " +
					"una línea por color, cada una con su color y su cantidad. Si el pedido es de un solo color, usa 'color' y 'cantidad' y NO envíes 'items'.",
					Items: &genai.Schema{
						Type: genai.TypeObject,
						Properties: map[string]*genai.Schema{
							"color":    {Type: genai.TypeString, Description: "Color/marca de esta línea (de la INFORMACIÓN DEL SERVICIO)."},
							"cantidad": {Type: genai.TypeInteger, Description: "Cantidad de cilindros de este color."},
						},
						Required: []string{"color", "cantidad"},
					}},
			},
			Required: []string{},
		},
	}

	// verificar_cliente: al inicio, apenas el cliente da su cédula, verifica si ya está
	// registrado en el backend (SIN efectos: no crea usuario ni envía código). Si existe,
	// el bot lo saluda por su nombre y NO le vuelve a pedir nombre/correo (igual que la app).
	verificarCliente := &genai.FunctionDeclaration{
		Name: "verificar_cliente",
		Description: "Verifica si un cliente ya está registrado en el sistema por su cédula. NO pidas la cédula para " +
			"usarla: llámala solo si el cliente DIO su cédula por su cuenta. Si existe, te devuelve su nombre.",
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"identificacion": {Type: genai.TypeString, Description: "Cédula o identificación (10 dígitos) que dio el cliente."},
			},
			Required: []string{"identificacion"},
		},
	}

	// calificar_conductor: cuando un pedido se entregó, el bot le pide al cliente calificar
	// al repartidor. Si el cliente da una nota (1-5) y un comentario opcional, se registra.
	calificar := &genai.FunctionDeclaration{
		Name: "calificar_conductor",
		Description: "Registra la calificación del cliente sobre el repartidor de su pedido recién entregado. " +
			"Úsala SOLO cuando el sistema indique que hay una CALIFICACIÓN PENDIENTE y el cliente te dé una nota " +
			"del 1 al 5 (y, opcionalmente, un comentario).",
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"estrellas":  {Type: genai.TypeInteger, Description: "Calificación del 1 (muy malo) al 5 (excelente)."},
				"comentario": {Type: genai.TypeString, Description: "Comentario opcional del cliente sobre el servicio del repartidor."},
			},
			Required: []string{"estrellas"},
		},
	}

	// mostrar_menu: presenta opciones como MENÚ TAPPABLE de WhatsApp (botones si 2-3, lista si
	// 4-10) para que el cliente elija sin escribir. Para colores/marcas, cantidad, repetir/cambiar,
	// o direcciones guardadas. El cliente toca y su elección vuelve como texto.
	mostrarMenu := &genai.FunctionDeclaration{
		Name: "mostrar_menu",
		Description: "Muestra al cliente un MENÚ TAPPABLE en WhatsApp (botones si son 2-3 opciones, o una " +
			"lista si son 4-10) para que elija tocando, sin escribir. Úsala SIEMPRE que ofrezcas opciones " +
			"fijas: colores/marcas de cilindro, cantidad, repetir/cambiar el pedido, o direcciones guardadas. " +
			"NO la uses para respuestas de texto libre. Máximo 10 opciones.",
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"cuerpo":   {Type: genai.TypeString, Description: "Texto/pregunta que acompaña al menú (ej: '¿Qué cilindro necesitas?')."},
				"opciones": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}, Description: "Opciones a mostrar, de 2 a 10. Cada una es el texto de un botón/fila (ej: 'Blanco', 'Amarillo (Duragas)')."},
			},
			Required: []string{"cuerpo", "opciones"},
		},
	}

	// cancelar_pedido: cancela el pedido ACTIVO del cliente cuando lo pide por WhatsApp.
	cancelar := &genai.FunctionDeclaration{
		Name: "cancelar_pedido",
		Description: "Cancela el pedido ACTIVO del cliente. Úsala SOLO cuando el cliente pida explícitamente " +
			"cancelar su pedido (ej. \"cancelar mi pedido\", \"ya no lo quiero\", \"anula mi pedido\"). Un " +
			"\"no\" o \"No, gracias\" suelto NUNCA es cancelar: contesta otra pregunta (por ejemplo, si guarda " +
			"la ubicación).",
		Parameters: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{}},
	}

	// esperar_conductor: el cliente aceptó ESPERAR a que se libere un repartidor (hasta 5 min).
	esperar := &genai.FunctionDeclaration{
		Name: "esperar_conductor",
		Description: "Úsala SOLO cuando el sistema ofreció esperar por falta de repartidor y el cliente " +
			"ACEPTA esperar (ej. elige \"Esperar\" o dice \"sí, espero\"). Inicia la espera de hasta 5 minutos.",
		Parameters: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{}},
	}

	// cancelar_espera: el cliente NO quiere esperar por el repartidor.
	cancelarEsp := &genai.FunctionDeclaration{
		Name: "cancelar_espera",
		Description: "Úsala SOLO cuando el sistema ofreció esperar por falta de repartidor y el cliente NO " +
			"quiere esperar (elige \"Cancelar\" o dice que no). Cancela el pedido en espera.",
		Parameters: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{}},
	}

	// programar_entrega: FUERA del horario laboral (o si el cliente pide otra hora), agenda la
	// entrega para una hora dentro del horario y de la ventana de 24h. El scheduler le escribe
	// al cliente a esa hora para confirmar el pedido.
	programar := &genai.FunctionDeclaration{
		Name: "programar_entrega",
		Description: "Agenda una ENTREGA PROGRAMADA cuando estamos fuera del horario laboral. Antes de llamarla " +
			"necesitas: color, cantidad, la ubicación de WhatsApp YA compartida y la hora deseada (NO pidas cédula). " +
			"Solo horas dentro del horario laboral y de las próximas 24 horas.",
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"color":          {Type: genai.TypeString, Description: "Color/marca del cilindro"},
				"cantidad":       {Type: genai.TypeInteger, Description: "Cantidad de cilindros"},
				"hora":           {Type: genai.TypeString, Description: "Hora deseada en formato HH:MM (24 horas)"},
				"dia":            {Type: genai.TypeString, Description: "'hoy' o 'manana' (si no se indica, se asume la próxima ocurrencia de esa hora)"},
				"identificacion": {Type: genai.TypeString, Description: "OPCIONAL. Cédula solo si el cliente la dio por su cuenta. NO la pidas."},
				"nombres":        {Type: genai.TypeString, Description: "OPCIONAL. El nombre que el cliente te dijo. Si no lo dijo se usa el de su WhatsApp; si ese no sirve como nombre, la herramienta te pedirá preguntárselo."},
			},
			Required: []string{"color", "cantidad", "hora"},
		},
	}

	// cancelar_programacion: el cliente ya no quiere la entrega que habia agendado. Sin esta
	// herramienta el modelo respondia "he cancelado la programacion" y la entrega seguia viva:
	// aparecia en el panel y le llegaba el mensaje de confirmacion a su hora.
	cancelarProg := &genai.FunctionDeclaration{
		Name: "cancelar_programacion",
		Description: "Cancela la ENTREGA PROGRAMADA que el cliente tenía agendada. Úsala cuando diga que " +
			"ya no la quiere, que la anules o que prefiere pedir en otro momento. NUNCA le digas que " +
			"cancelaste una programación sin haber llamado a esta herramienta.",
		Parameters: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{}},
	}

	tools := []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{escalar, registrar, verificarCliente, calificar, mostrarMenu, cancelar, esperar, cancelarEsp, programar, cancelarProg}}}

	return &Agent{cfg: cfg, modelo: modelo, store: store, catalog: catalogClient, gr: grClient, tools: tools}, nil
}

// HandleMessage procesa un mensaje del cliente y devuelve la respuesta para WhatsApp.
// Todo el estado del turno vive en t (ver el tipo turno): el Agent es compartido por
// todas las goroutines y no puede guardar nada de un cliente concreto.
func (a *Agent) HandleMessage(ctx context.Context, from, text string) (Resultado, error) {
	t := &turno{}

	// "El próximo pedido será amarillo" no es un pedido para ahora (15/12, ver recienentregado.go).
	// Va antes de la ficha: si no, el color y la cantidad de esa frase quedan anotados como pedido.
	if msg, ok := a.ResponderProximoPedido(from, text); ok {
		log.Printf("[proximo-pedido] %s habló de su próximo pedido; no se abre ninguno", from)
		return Resultado{Texto: msg}, nil
	}

	// Ficha del pedido: se anota lo que el cliente acaba de decir (color, cantidad, hora) ANTES
	// de llamar al modelo, para que el prompt ya lo refleje y los candados no tengan que
	// adivinarlo del historial (ver internal/agent/encurso.go).
	notaFicha := a.anotarDelMensaje(from, text)

	// Vigilancia pasiva: avisa al grupo si el mensaje parece un sondeo del negocio en vez de un
	// pedido. Va en su propia goroutine y NO altera la respuesta: el modelo ya tiene prohibido
	// hablar de otra cosa, así que esto solo hace que un humano se entere.
	go a.revisarSondeo(from, text)

	contents := append(a.store.History(from), &genai.Content{
		Role:  "user",
		Parts: []*genai.Part{{Text: text}},
	})

	// El system prompt se arma en cada mensaje: comportamiento (estático) + información
	// del servicio (dinámica, traída del backend con caché). Así reflejamos cambios de
	// productos, colores o precios sin reiniciar el agente. Se devuelve en DOS piezas para
	// poder cachear la fija (ver construirSistema y internal/llm).
	sistemaFijo, systemPrompt := a.construirSistema(from)
	if notaFicha != "" {
		systemPrompt += "\n\nÚLTIMO DATO DEL CLIENTE: " + notaFicha
	}

	reply := ""
	for round := 0; round < maxToolRounds; round++ {
		resp, err := a.modelo.Generate(ctx, llm.System{Estatico: sistemaFijo, Volatil: systemPrompt}, contents, a.tools)
		if err != nil {
			// El pedido YA se creó en el backend en este turno y el modelo se cayó después
			// (timeout, 429). Decirle al cliente "tuvimos un inconveniente" sería mentirle:
			// su gas va en camino y volvería a pedirlo -> pedido duplicado. Se responde con
			// el desenlace REAL y se guarda en el historial para que el modelo lo recuerde.
			if t.ultimoPedido.ok || t.ultimoPedido.enEspera {
				log.Printf("[turno] %s: el modelo falló (%v) pero el pedido SÍ se registró; se confirma igual", from, err)
				texto := a.mensajeDelPedido(t, from)
				a.store.AppendUser(from, text)
				a.store.AppendModel(from, texto)
				return Resultado{Texto: texto, Escalo: t.escalado}, nil
			}
			return Resultado{}, err
		}
		if resp.Content == nil {
			break // el modelo no devolvio nada utilizable
		}

		if len(resp.Calls) > 0 {
			contents = append(contents, resp.Content) // turno del modelo con las llamadas
			respParts := make([]*genai.Part, 0, len(resp.Calls))
			for _, c := range resp.Calls {
				result := a.runTool(t, from, c.Name, c.Args)
				respParts = append(respParts, &genai.Part{
					FunctionResponse: &genai.FunctionResponse{
						// El ID es lo que empareja el resultado con su llamada. Gemini casa
						// por nombre y lo deja vacio sin quejarse; Anthropic lo exige.
						ID:       c.ID,
						Name:     c.Name,
						Response: map[string]any{"result": result},
					},
				})
			}
			contents = append(contents, &genai.Content{Role: "user", Parts: respParts})
			// Una pregunta por turno: si en este round ya se envió un menú, cortamos aquí (no
			// pedimos otro round que podría mandar una segunda pregunta). El texto no se envía
			// porque menuSent hace que el llamador solo muestre el menú.
			if t.menuSent {
				break
			}
			continue // vuelve a llamar al modelo con los resultados
		}

		reply = strings.TrimSpace(resp.Text)
		break
	}

	// Lo que ESCRIBIÓ EL MODELO, antes de que ningún candado lo toque. La invariante de fin de
	// turno (turnocolgado.go) lo necesita: su premisa —"el cliente quedó esperando al bot"— solo
	// vale para texto del modelo. Cuando un candado reemplaza la respuesta, ese texto es una
	// decisión deliberada del código (avisarle que buscamos repartidor, pedirle la ubicación
	// para verificar cobertura) y agregarle un "¿seguimos?" encima lo contradice.
	//
	// Se compara el texto final contra este, en vez de marcar una bandera en cada candado:
	// así un candado nuevo queda cubierto sin que nadie tenga que acordarse de marcarlo.
	dijoElModelo := reply

	// Red de seguridad: a veces el modelo (flash-lite) "narra" la herramienta mostrar_menu
	// escribiendo su JSON {cuerpo, opciones} como TEXTO en vez de invocarla de verdad, y el
	// cliente vería ese JSON crudo. Si detectamos ese JSON en la respuesta y aún no se envió
	// un menú, lo enviamos como menú interactivo real y limpiamos el texto (nunca dejamos salir
	// el JSON al cliente).
	if !t.menuSent {
		if cuerpo, opciones, preamble, ok := extractLeakedMenu(reply); ok {
			mensaje := strings.TrimSpace(cuerpo)
			if preamble != "" {
				if mensaje != "" {
					mensaje = preamble + "\n\n" + mensaje
				} else {
					mensaje = preamble
				}
			}
			if mensaje == "" {
				mensaje = "Elige una opción 👇"
			}
			if len(opciones) >= 2 && len(opciones) <= 10 {
				if err := a.mandarMenu(from, mensaje, opciones); err == nil {
					t.menuSent = true
					t.lastMenuText = mensaje + "\n• " + strings.Join(opciones, "\n• ")
				}
			}
			// Enviara o no el menú, no dejamos el JSON crudo en el texto que se guarda/manda.
			reply = mensaje
		}
	}

	// Red de seguridad CRÍTICA contra el pedido fantasma: el modelo NO puede decirle al cliente
	// que su pedido está "confirmado / en camino / con repartidor asignado" si en este turno NO
	// llamó a registrar_pedido con éxito. El 03/09 pasó en producción: el cliente compartió su
	// ubicación y el bot respondió "tu pedido está confirmado y el repartidor en camino" sin
	// haber llamado a la herramienta — un pedido que nunca existió, un cliente esperando gas que
	// nadie iba a llevar. El prompt ya lo prohíbe, pero esto es el candado que no depende del
	// modelo: si afirma una confirmación sin respaldo, se reemplaza por un mensaje honesto.
	//
	// Un pedido es fantasma solo si la afirmación es FALSA. No basta con que este turno no haya
	// llamado la herramienta: el cliente pudo pedir hace dos mensajes y ahora solo estar dando
	// una referencia de su casa. El 10/09 le pasó a Ilda — su pedido #231 estaba registrado
	// (Carlos, placa ABB04517), escribió "a lado de la funeraria", el modelo repitió con razón
	// que su pedido estaba confirmado, y el candado le respondió "tuve un problema al registrar
	// tu pedido" y la hizo repetir color, cantidad y ubicación de un pedido que ya existía.
	// Por eso se pregunta por el estado DURABLE (igual que hace la cancelación), no por un
	// booleano del turno: si el pedido ya vive, no hay nada que rescatar.
	// Tampoco si en este turno se DERIVÓ al equipo: el cliente se quejaba (Edison, 12/10: "Nunka
	// llego" con el pedido recién cancelado -> ticket #119) y el modelo le hablaba de su pedido;
	// forzar un registro le mandaba el menú de colores como si quisiera pedir otra vez.
	if !t.menuSent && !t.escalado && !t.ultimoPedido.ok && !t.ultimoPedido.enEspera &&
		(afirmaPedidoConfirmado(reply) || (!t.programo && afirmaProgramado(reply))) {
		// Si el cliente pidió PROGRAMAR (dijo una hora) y el modelo afirmó sin llamar la tool, lo
		// que hay que forzar es la PROGRAMACIÓN, no un registro inmediato. Pasó con María Elena el
		// 05/09: pidió agendar para las 18:30, el modelo lo confirmó sin llamar programar_entrega,
		// y el candado del fantasma le forzó una ESPERA de conductor. La programación nunca se
		// creó y a las 18:30 no iba a pasar nada, aunque un humano ya le había confirmado la hora.
		switch {
		case a.tienePedidoVivo(from):
			log.Printf("[fantasma] %s: el modelo afirmó un pedido y el pedido EXISTE; no se fuerza nada", from)
		case !t.programo && a.store.TieneProgramacionViva(from):
			// Le recordó una entrega que SÍ está agendada. Antes solo se miraba esto si el cliente
			// estaba pidiendo agendar en ese momento: a Edgar (06/10 06:48) le recordó su entrega de
			// las 08:00, el candado no la vio, forzó un pedido inmediato y le contestó "tuve un
			// problema al registrar tu pedido".
			log.Printf("[fantasma] %s: el modelo habló de una programación que EXISTE; no se fuerza nada", from)
		case !t.programo && a.clienteQuiereProgramar(from):
			if a.store.TieneProgramacionViva(from) {
				log.Printf("[fantasma] %s: el modelo afirmó una programación y la programación EXISTE; no se fuerza nada", from)
				break
			}
			log.Printf("[fantasma] %s: el modelo afirmó una programación sin llamar programar_entrega; se fuerza", from)
			if forzado, ok := a.forzarProgramacionSiHaceFalta(t, from); ok {
				reply = forzado
			}
		case !a.dentroDeHorario(time.Now().In(zonaEcuador)):
			// Fuera de horario no puede existir un pedido inmediato: forzarlo solo fallaba y el
			// cliente recibía "tuve un problema al registrar" a la primera (23/09 y 02/10, ~22:40).
			// Se le pide con amabilidad lo que falta y el modelo sigue con la programación.
			log.Printf("[fantasma] %s: afirmó un pedido fuera de horario; no se fuerza, se pide lo que falta", from)
			reply = a.loQueFaltaParaElPedido(from)
		case !a.tieneUbicacion(from):
			// Sin ubicación el pedido no puede existir: forzar el registro solo fallaba, el modelo
			// reescribía "no pude completar tu pedido, ya avisé al equipo" y otro candado abría un
			// ticket. Pasó el 19/10 16:49 (ticket #151): el cliente solo preguntó "hasta qué hora
			// hacen las entregas sector el vergel" y el modelo, al contestar, dijo que su cilindro
			// salía "en camino" apenas mandara la ubicación. Se quita SOLO la frase que afirma el
			// pedido (el resto contestaba lo que preguntó) y se le pide lo que falta.
			log.Printf("[fantasma] %s: afirmó un pedido sin ubicación; no se fuerza, se quita la afirmación", from)
			reply = a.sinAfirmarElPedido(reply, from)
		default:
			log.Printf("[fantasma] %s: el modelo afirmó un pedido sin registrar_pedido; se fuerza el registro", from)
			if forzado, ok := a.forzarRegistroSiHaceFalta(t, from); ok {
				reply = forzado
			}
		}
	}

	// Mismo candado para la CANCELACIÓN: si el modelo dijo "he cancelado tu pedido" sin haber
	// llamado a cancelar_pedido, el pedido sigue vivo. El 03/09 pasó: el bot dijo cancelado y el
	// pedido quedó activo hasta que el conductor lo canceló a mano. Si NO se canceló en este
	// turno pero el modelo lo afirma, se cancela en código. t.cancelo lo marca el
	// dispatch de la tool.
	//
	// PERO solo si el cliente pidió cancelar (08/12). El 27/11 Raúl tocó "No, gracias" para NO
	// guardar su dirección; el modelo lo leyó como "no quiero el pedido", dijo "cancelé tu pedido"
	// y este candado lo canceló DE VERDAD (#1228). Si lo que escribió no suena a cancelar (un "no"
	// suelto contesta otra pregunta), no se cancela nada: se le pregunta.
	if !t.cancelo && afirmaCancelado(reply) {
		if pideCancelarPedido(text) || dudaDeCancelar(text) {
			log.Printf("[fantasma] %s: el modelo dijo cancelado sin llamar cancelar_pedido; se fuerza", from)
			if forzado, ok := a.forzarCancelacionSiHaceFalta(from); ok {
				reply = forzado
			}
		} else if _, hay := a.store.GetActivePedido(from); hay {
			log.Printf("[fantasma] %s: el modelo dijo cancelado y el cliente no lo pidió (%q); NO se cancela", from, text)
			reply = "Tu pedido sigue en curso 😊 ¿Quieres cancelarlo? Si es así, escríbeme *cancelar* y lo hago."
		}
	}

	// Y el mismo candado para la ENTREGA AGENDADA. Hasta el inventario del 11/09 esta acción no
	// tenía ninguna protección: si el modelo decía "cancelé tu entrega programada" sin llamar la
	// herramienta, la entrega seguía viva y al cliente le llegaba el pedido a su hora. No hay
	// bandera de turno que mirar (cancelar_programacion no marca t), así que la condición es el
	// ESTADO: si el modelo lo afirma y la programación sigue viva, no ocurrió.
	if afirmaProgramacionCancelada(reply) && a.store.TieneProgramacionViva(from) {
		log.Printf("[fantasma] %s: el modelo dijo cancelada la programación y sigue viva; se fuerza", from)
		if forzado, ok := a.forzarCancelacionProgramadaSiHaceFalta(from); ok {
			reply = forzado
		}
	}

	// Candado del AVISO AL EQUIPO: si el modelo le prometió al cliente que alguien lo va a
	// contactar pero no derivó, esa promesa no la cumple nadie. Se deriva en código para que
	// el ticket exista. El texto del modelo se respeta: ahora además es verdad.
	if !t.escalado && afirmaAvisoAlEquipo(reply) {
		a.forzarAvisoAlEquipoSiHaceFalta(t, from)
	}

	// Candado del ENLACE DE SEGUIMIENTO: el enlace de un pedido anterior queda escrito en el
	// historial y el modelo lo repite como si fuera del pedido de ahora. El 10/09 le mandó a
	// David el enlace del #233 (que él ya había cancelado) al confirmarle el #234. Solo puede
	// salir el enlace del pedido VIVO; ver seguimientolink.go.
	reply = a.revisarEnlaceDeSeguimiento(from, reply)

	// Decir que no tenemos app es FALSO y el propio bot la promociona en la bienvenida.
	// Caso del 06/11: un anuncio trajo gente pidiendo la app y el modelo les dijo que no
	// existe. Ver app.go.
	reply = a.revisarNegativaDeApp(from, reply)

	// Y la CARA POSITIVA: si en este turno se confirmó un pedido que trae enlace en vivo y el
	// modelo lo omitió al redactar, se anexa en código. El 01/10 el pedido #321 se creó bien y el
	// backend mandó el token, pero el modelo no lo copió y el cliente no recibió el seguimiento.
	if t.ultimoPedido.ok && t.ultimoPedido.Seguimiento != "" {
		reply = a.garantizarEnlaceDeSeguimiento(from, reply, t.ultimoPedido.Seguimiento)
	}
	// Con el pedido confirmado, una línea para bajar la app (ver LineaAppEnCamino).
	if t.ultimoPedido.ok {
		reply = ConInvitacionApp(reply)
	}

	// Candado de COBERTURA: el modelo no puede rechazar a un cliente por el NOMBRE de su
	// barrio. El 11/09 le dijo a Israel que no llegábamos a La Gloria (un barrio de Cuenca,
	// donde sí atendemos) y lo perdió. La cobertura se decide por coordenadas, y esa negativa
	// la da fueraDeCobertura antes de que el modelo conteste; ver cobertura.go.
	reply = a.revisarNegativaDeCobertura(from, reply)

	// Y la otra cara del mismo candado: tampoco puede PROMETER cobertura por un nombre. El 15/09
	// dio por cubiertos Paute, Sígsig, Gualaceo y Santa Isabel —cuatro cantones de Azuay donde no
	// operamos— y pasó directo a ofrecer el pedido, sin llegar a consultar la geocerca.
	reply = a.revisarCoberturaAfirmada(from, reply)

	// Y la cara POSITIVA: cuando la geocerca SÍ confirmó la zona, el cliente tiene que
	// enterarse. El 24/09 uno preguntó en qué parte de Cuenca se atiende, mandó el pin para que
	// se lo confirmaran y el bot pasó directo al menú de colores sin decirle que sí. Ver
	// cobertura.go: el nombre del sector lo pone el backend, no el modelo.
	reply = a.revisarCoberturaConfirmada(from, reply)

	// Si en este turno se ordenaron sus direcciones repetidas (dos "Casa"), se le dice a cuál va y qué se quitó.
	// En código: es el destino de su gas, no se le puede dejar al modelo. Ver casasrepetidas.go.
	if strings.TrimSpace(reply) != "" {
		reply = a.conAvisoDeCasas(from, reply)
	}

	// Y que no le pida el pin a quien acaba de mandarlo. El 15/09, con tres ubicaciones seguidas,
	// le contestó "compárteme tu ubicación" a una que ya tenía guardada: el pin no se perdió, el
	// modelo arrastró el turno anterior. Hacerle repetir algo que ya hizo le hace dudar de si el
	// bot lo escucha, justo cuando iba a pedir.
	reply = a.revisarPedidoDeUbicacionRedundante(from, reply)

	// Candado de PROTECCIÓN DE DATOS: nadie da su cédula sin haber autorizado antes que la
	// tratemos. El modelo decide cuándo pedirla (behavior.md §8), así que no hay un estado
	// previo sobre el que interceptar: se mira la respuesta ya escrita y, si le está pidiendo
	// la cédula a alguien que no dio permiso, se reemplaza por el menú de consentimiento.
	// Ver consentimiento.go: este candado es la UX; la garantía es la compuerta de las tools.
	reply = a.revisarPeticionDeCedula(t, from, reply)

	// Candado del REPARTIDOR: con el pedido en la cola esperando conductor, el modelo no puede
	// decir que el repartidor viene ni cuánto tarda. Va DESPUÉS del candado del fantasma a
	// propósito: aquel rescata el pedido que no existe, y este corrige lo que se dice del que sí
	// existe pero todavía no tiene a nadie asignado. Ver repartidorprometido.go.
	reply = a.revisarRepartidorPrometido(from, reply)

	// Candado de la HORA AMBIGUA: "a las 7" no dice si son las 07:00 o las 19:00, y con el
	// horario del negocio (07:00-19:00) las dos son válidas, así que no se puede desempatar por
	// horario. Se pregunta con dos botones en vez de adivinar: acertar la mitad de las veces
	// significa media entrega a la hora equivocada. Ver horaambigua.go.
	if !t.menuSent {
		if h, ambigua := horaAmbigua(text); ambigua {
			if a.preguntarPorLaHoraAmbigua(t, from, h) {
				reply = ""
			}
		}
	}

	// Candado del CAMBIO DE COLOR: el modelo no puede prometer un intercambio de cilindros que
	// el negocio no hace. El 24/09 le dijo dos veces a un cliente con envases AZULES que se los
	// cambiaba por BLANCOS —cambio que no está en la tabla del panel— y un operador tuvo que
	// entrar al chat a explicárselo. Se verifica contra el backend; si no está configurado, se
	// dice la verdad y se deriva. Ver cambiocolor.go.
	reply = a.revisarCambioDeColorPrometido(t, from, text, reply)

	// Candado del MENÚ: que existan botones no sirve de nada si el modelo decide no mandarlos.
	// Si preguntó el color o la cantidad en texto plano, el menú lo manda el CÓDIGO —con el
	// mismo texto del modelo como cuerpo, para no perderle el tono—. Ver menuseguro.go.
	reply = a.revisarMenuDeProducto(t, from, reply)

	// INVARIANTE DE FIN DE TURNO. Va la ÚLTIMA, después de todos los candados: cualquiera de
	// ellos puede haber reescrito la respuesta, y lo que importa es cómo queda el turno al
	// final, no cómo lo dejó el modelo. No mira frases —eso ya lo hacen los candados—, sino la
	// forma: un turno que no llamó ninguna herramienta y no le devuelve el turno al cliente
	// deja la conversación esperando a un bot que no va a volver a hablar. Ver turnocolgado.go
	// y el caso de Doris (21/09).
	if a.turnoQuedaColgado(t, from, reply, dijoElModelo) {
		if a.listoParaRegistrar(from) {
			// Ya dio TODO (color, cantidad y la ubicación de ahora): lo que espera es su pedido,
			// no un "¿Seguimos con tu pedido?". Ver listoParaRegistrar.
			log.Printf("[colgado] %s: tenía todo para pedir y el modelo no registró; se registra en código", from)
			if forzado, ok := a.forzarRegistroSiHaceFalta(t, from); ok {
				if forzado == "" { // salió un menú (p. ej. confirmar la dirección)
					reply = ""
				} else {
					reply = strings.TrimSpace(reply) + "\n\n" + forzado
				}
			}
		} else {
			reply = a.rescatarTurnoColgado(from, reply)
		}
	}

	// UN SOLO SALUDO. Si el código acaba de presentarse (bienvenida.go), el modelo NO puede saludar
	// otra vez: 70 clientes del histórico recibieron dos saludos seguidos, varios contradictorios
	// ("¡Hola, Doris!" + "¡Buenas noches, Doris!" nueve segundos después). Se resuelve quitándolo en
	// código y no pidiéndoselo al prompt, porque el prompt es la mitad del problema: behavior.md le
	// ORDENA saludar. Ver saludounico.go.
	reply = a.revisarSaludoDuplicado(from, reply)

	// EL PORTERO DE HECHOS, la última palabra. Los once candados de arriba ARREGLAN cada uno su
	// caso; este audita lo que quedó: si el mensaje todavía afirma un hecho operativo (pedido
	// registrado, entrega agendada, equipo avisado, pedido cancelado, repartidor en ruta) que el
	// ESTADO no sostiene, no sale. Va después de rescatarTurnoColgado porque ese también reescribe.
	// Ver porterodehechos.go y specs/afirmaciones-respaldadas-por-estado.md.
	reply = a.revisarHechosAfirmados(t, from, reply)

	// LA PRESENTACIÓN, si sigue pendiente. Si el turno acabó en menú ya viajó en su cuerpo
	// (mandarMenu la consumió) y aquí no queda nada. Va al final porque el portero de hechos y el
	// rescate de turno colgado pueden reescribir el mensaje entero. Ver bienvenidaunida.go.
	if strings.TrimSpace(reply) != "" {
		reply = a.conBienvenida(from, reply)
	}

	// Turno del modelo para el HISTORIAL. Si en este turno se envió un menú interactivo,
	// guardamos la PREGUNTA del menú (cuerpo + opciones), NO un texto vacío ni el fallback:
	// así el modelo recuerda qué preguntó y no repite el menú. El historial solo guarda texto,
	// por eso sin esto los menús (function calls) quedaban invisibles para el modelo.
	modelTurn := reply
	if t.menuSent && t.lastMenuText != "" {
		modelTurn = t.lastMenuText
	}
	if strings.TrimSpace(modelTurn) == "" {
		// Sin menú y sin texto real: recién aquí cae el fallback visible al cliente.
		reply = "Disculpa, no pude procesar tu mensaje. ¿Podrías reformularlo?"
		modelTurn = reply
	}

	a.store.AppendUser(from, text)
	a.store.AppendModel(from, modelTurn)
	// La bandera de "ya me presenté" vale para ESTE turno y se apaga al cerrarlo: si se quedara
	// encendida, el candado seguiría recortando saludos legítimos a mitad de la conversación —un
	// "¡Hola, David! ¿Lo mismo de la última vez?" tiene todo el derecho a saludar (behavior.md:103).
	a.store.LimpiarYaSePresento(from)
	return Resultado{
		Texto:       reply,
		MenuEnviado: t.menuSent,
		MenuTexto:   t.lastMenuText,
		Escalo:      t.escalado,
	}, nil
}

// extractLeakedMenu detecta cuando el modelo escribió una llamada a mostrar_menu como TEXTO
// (un objeto JSON con "cuerpo" y "opciones") en vez de invocar la herramienta. Devuelve el
// cuerpo, las opciones y el texto que venía ANTES del JSON (preámbulo), y ok=true si lo halló.
func extractLeakedMenu(s string) (cuerpo string, opciones []string, preamble string, ok bool) {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "", nil, "", false
	}
	// Recorremos emparejando llaves (respetando strings/escapes) para aislar el objeto JSON.
	depth, end := 0, -1
	inStr, esc := false, false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return "", nil, "", false
	}
	var m struct {
		Cuerpo   string   `json:"cuerpo"`
		Opciones []string `json:"opciones"`
	}
	if err := json.Unmarshal([]byte(s[start:end+1]), &m); err != nil || len(m.Opciones) < 2 {
		return "", nil, "", false
	}
	// Limpiamos el preámbulo de cercos de código markdown (``` / ```json) que suele dejar el modelo.
	pre := strings.TrimSpace(s[:start])
	pre = strings.TrimRight(pre, "`\n ")
	pre = strings.TrimSpace(strings.TrimSuffix(pre, "json"))
	pre = strings.TrimRight(pre, "`\n ")
	return m.Cuerpo, m.Opciones, strings.TrimSpace(pre), true
}

func (a *Agent) runTool(t *turno, from, name string, args map[string]any) string {
	// Se registra CADA herramienta con sus argumentos y lo que devolvio. Sin esto, cuando el
	// bot hace algo raro en produccion solo queda su mensaje final y hay que adivinar que
	// llamo: asi paso el 27/08 con la reprogramacion de una clienta real.
	log.Printf("[tool] %s %s args=%v", from, name, args)
	t.sinEfecto = false // lo levanta la propia herramienta si resultó ser solo una instrucción
	res := a.runToolInterno(t, from, name, args)
	// Ver turnocolgado.go: solo cuenta como "el bot hizo algo" la herramienta que de verdad
	// hizo algo. Una que devolvió una instrucción al modelo deja la conversación igual que
	// antes, y el turno puede quedar colgado lo mismo.
	if !t.sinEfecto {
		t.huboHerramienta = true
	}
	corte := res
	if len(corte) > 160 {
		corte = corte[:160] + "..."
	}
	log.Printf("[tool] %s %s -> %s", from, name, strings.ReplaceAll(corte, "\n", " "))
	return res
}

func (a *Agent) runToolInterno(t *turno, from, name string, args map[string]any) string {
	switch name {
	case "escalar_al_dueno":
		t.escalado = true
		motivo, _ := args["motivo"].(string)
		resumen, _ := args["resumen"].(string)
		id := a.crearTicketSoporte(from, motivo, resumen)
		if id > 0 {
			return fmt.Sprintf("Se creó el caso de soporte #%d y el equipo fue notificado. Dile al cliente que "+
				"su caso quedó registrado y que pronto lo contactará una persona del equipo.", id)
		}
		return "No se pudo registrar el caso, pero el equipo fue notificado. Dile al cliente que pronto lo contactarán."

	case "verificar_cliente":
		return a.verificarCliente(t, from, args)

	case "mostrar_menu":
		return a.mostrarMenu(t, from, args)

	case "calificar_conductor":
		return a.calificarConductor(t, from, args)

	case "registrar_pedido":
		a.anotarDeTool(from, args, conversation.FlujoInmediato)
		antesEscalado := t.escalado
		result := a.registrarPedido(t, from, args)
		// La escalación se marca EXPLÍCITAMENTE dentro de registrarPedido (t.escalado) solo en
		// las derivaciones reales. Antes se adivinaba buscando "dueño" en el texto, y el mensaje
		// del flujo de ESPERA ("NO derives al dueño...") disparaba un falso positivo que creaba
		// tickets y borraba la conversación en un flujo normal.
		if t.escalado && !antesEscalado {
			a.crearTicketSoporte(from, "Fallo al registrar un pedido", result)
		}
		return result

	case "cancelar_pedido":
		t.cancelo = true
		return a.cancelarPedido(from)

	case "esperar_conductor":
		return a.esperarConductor(from)

	case "programar_entrega":
		t.programo = true
		a.anotarDeTool(from, args, conversation.FlujoProgramacion)
		return a.programarEntrega(from, args)

	case "cancelar_programacion":
		return a.cancelarProgramacion(from)

	case "cancelar_espera":
		return a.cancelarEspera(from)
	}
	return "Función desconocida: " + name
}

// verificarCliente consulta al backend si el cliente ya existe (por cédula) SIN efectos
// secundarios. Si existe, guarda su perfil local para no volver a pedirle nombre/correo y
// le indica al modelo que lo salude por su nombre. Si no existe (o falla la consulta),
// deja que el flujo de registro continúe normalmente.
func (a *Agent) verificarCliente(t *turno, from string, args map[string]any) string {
	identificacion := strings.TrimSpace(str(args["identificacion"]))
	if identificacion == "" {
		return soloInstruccion(t, "Falta la cédula del cliente. Pídesela para verificar si ya está registrado.")
	}
	// COMPUERTA de protección de datos: sin autorización, su cédula no se consulta ni se guarda.
	// Consultarla en el backend YA es tratarla. Decide por ESTADO, no por el texto de la
	// respuesta: es la garantía real de que un dato personal no entra cuando su dueño no ha dicho
	// que sí. Ver consentimiento.go.
	if a.consentimientoNiega(from) {
		log.Printf("[consentimiento] %s: se bloquea verificar_cliente, sin autorización de datos", from)
		return a.instruccionSinConsentimiento(from, "NO se consultó su cédula")
	}
	// El consentimiento se capturó por teléfono antes de tener la cédula; ahora que la hay, se
	// consolida en el backend, que es donde el negocio lo necesita.
	a.sincronizarConsentimiento(from, identificacion)
	info, err := a.gr.ClientExists(identificacion)
	if err != nil {
		// Fallo técnico: no bloqueamos el pedido, seguimos el registro normal. Va como
		// soloInstruccion porque la consulta NO llegó a ocurrir: el cliente sigue igual que
		// antes de llamarla, y si el modelo remata con "un momento, ya verifico" el turno
		// queda colgado igual (ver turnocolgado.go). Es el camino por el que el caso de Doris
		// se repetiría con el backend caído.
		return soloInstruccion(t, "No se pudo verificar al cliente en este momento; continúa pidiéndole su nombre completo para registrarlo (NO pidas correo).")
	}
	if !info.Existe {
		return "El cliente NO está registrado todavía. Continúa el registro: pídele SOLO su nombre completo (NO pidas correo electrónico; no hace falta)."
	}
	// Cliente existente: persistimos su perfil para reutilizar sus datos y no volver a pedirlos.
	a.store.SetProfile(from, conversation.Profile{
		Identificacion: identificacion,
		Nombres:        info.Nombres,
		Correo:         info.Correo,
	})
	return fmt.Sprintf("El cliente YA está registrado. Nombre: %s. Correo: %s. Salúdalo por su nombre y NO le "+
		"pidas nombre ni correo. Para el pedido solo necesitas: color/marca, cantidad y su ubicación de WhatsApp.",
		info.Nombres, info.Correo)
}

// mostrarMenu envía al cliente un menú interactivo (botones o lista) con las opciones dadas.
// Marca menuSent para que el llamador NO envíe además un texto. Si falla, pide usar texto.
func (a *Agent) mostrarMenu(t *turno, from string, args map[string]any) string {
	// Tope de UNA pregunta por turno: si ya se envió un menú en este turno, NO enviamos otro.
	// Evita que el modelo encadene color + cantidad de un tiro (y se adelante asumiendo la
	// elección). El segundo menú se rechaza y se le pide al modelo esperar la respuesta.
	if t.menuSent {
		return "Ya enviaste un menú en este turno. NO envíes otro menú ni otra pregunta: espera a que el cliente responda el que ya mandaste."
	}
	cuerpo := strings.TrimSpace(str(args["cuerpo"]))
	var opciones []string
	if raw, ok := args["opciones"].([]any); ok {
		for _, v := range raw {
			if s := strings.TrimSpace(str(v)); s != "" {
				opciones = append(opciones, s)
			}
		}
	}
	if cuerpo == "" || len(opciones) < 2 {
		return soloInstruccion(t, "Para un menú necesito un texto y al menos 2 opciones. Si hay menos, responde por texto normal.")
	}
	if len(opciones) > 10 {
		return soloInstruccion(t, "El menú admite máximo 10 opciones. Muéstrale las principales o pídeselo por texto.")
	}
	// Un menú es una PROMESA: todas sus opciones tienen que valer. Si una ofrece escribir la
	// dirección —que el bot no puede aceptar—, no sale. Ver menutrampa.go.
	if menuOfreceEscribirDireccion(opciones) {
		return avisoMenuTrampa(from)
	}
	// SALUDO DUPLICADO: si el código recién se presentó, el menú NO puede saludar otra vez. Es el
	// mismo problema de los 103 clientes que recibieron dos saludos, pero en el CUERPO DEL MENÚ:
	// revisarSaludoDuplicado solo actúa sobre `reply`, y cuando el turno acaba en menú el cuerpo
	// sale directo. Se quita aquí, antes de mandarlo. Caso real: 593995446872 (2-oct), todos los 7
	// casos del 2-oct son menús con saludo repetido. Ver saludounico.go.
	cuerpo = a.limpiarSaludoDelCuerpoDeMenu(from, cuerpo)
	if err := a.mandarMenu(from, cuerpo, opciones); err != nil {
		return soloInstruccion(t, "No pude enviar el menú (motivo: "+err.Error()+"). Preséntale las opciones por texto normal.")
	}
	t.menuSent = true
	// Guardamos la pregunta del menú para el historial (ver turno.lastMenuText): así, en el
	// próximo mensaje, el modelo recuerda qué ofreció y no vuelve a mandar el mismo menú.
	t.lastMenuText = cuerpo + "\n• " + strings.Join(opciones, "\n• ")
	return "MENÚ ENVIADO al cliente con esas opciones. NO repitas las opciones por texto; espera a que elija."
}

// calificarConductor registra la calificación del cliente sobre el conductor de un pedido
// entregado. Re-autentica al cliente (la calificación puede llegar horas después) y envía la
// reseña por el flujo real (ratingOrder). Limpia el estado pendiente al terminar.
func (a *Agent) calificarConductor(t *turno, from string, args map[string]any) string {
	rating, ok := a.store.GetPendingRating(from)
	if !ok || rating.PedidoID <= 0 {
		return soloInstruccion(t, "No hay un pedido pendiente de calificación en este momento. Agradécele e invítalo a un nuevo pedido.")
	}
	estrellas := toInt(args["estrellas"])
	if estrellas < 1 || estrellas > 5 {
		return soloInstruccion(t, "La calificación debe ser un número del 1 al 5. Pídele al cliente que indique cuántas estrellas (1 a 5).")
	}
	comentario := strings.TrimSpace(str(args["comentario"]))

	account, ok := a.store.GetAccount(from)
	if !ok || account.Username == "" {
		a.store.ClearPendingRating(from)
		return "No pude registrar la calificación (no encuentro la cuenta del cliente). Agradécele de todos modos por su tiempo."
	}
	// JWT fresco: la calificación puede llegar mucho después del pedido, re-autenticamos.
	tokens, err := a.gr.Login(account.Username, account.Password)
	if err != nil {
		// Se limpia el pendiente TAMBIÉN aquí (antes este camino lo dejaba vivo y el saludo
		// seguía pidiendo la calificación en cada conversación nueva).
		a.store.ClearPendingRating(from)
		return "No se pudo registrar la calificación en este momento (motivo: " + err.Error() + "). Agradécele igualmente."
	}
	if err := a.gr.RatingOrder(tokens.Access, rating.PedidoID, estrellas, comentario); err != nil {
		a.store.ClearPendingRating(from)
		return "No se pudo registrar la calificación (motivo: " + err.Error() + "). Agradécele igualmente por su tiempo."
	}
	a.store.ClearPendingRating(from)
	// FIN DEL CICLO: entregado y calificado. La próxima conversación arranca limpia, para que un
	// "hola" de mañana no venga con el color, la cantidad y la dirección de este pedido pegados
	// detrás (ver cierreciclo.go). La despedida que el modelo redacte a continuación sí queda:
	// se escribe en el historial al cerrar el turno, ya sobre la memoria vacía.
	a.cerrarCicloDeConversacion(from, "pedido entregado y calificado")
	// La invitación a guardarnos en contactos va TAL CUAL en la despedida. Este camino es el del
	// cliente que ESCRIBE su calificación en vez de tocar el botón (el del botón lo resuelve
	// ResponderCalificacion, que ya la añade). Se le dicta el texto al modelo en vez de dejarlo
	// redactar: es un mensaje de marca y tiene que decir lo mismo por los dos caminos.
	return fmt.Sprintf("¡Calificación de %d/5 registrada con éxito para el repartidor %s! Agradécele "+
		"calurosamente al cliente por su tiempo y su preferencia, y TERMINA tu mensaje con este "+
		"texto EXACTO, sin cambiarle nada:\n\n%s", estrellas, rating.Conductor, MensajeGuardarContacto())
}

// nombreDe devuelve el nombre del cliente si lo conocemos, "" si no. Para los avisos.
func (a *Agent) nombreDe(from string) string {
	return conversation.NombreDe(a.store, from)
}

// crearTicketSoporte reporta una escalación del agente por el ÚNICO camino de fallos
// (notify.ReportarFallo): ticket + marca en el chat + correo + Telegram. Devuelve el id del
// ticket (0 si no se pudo crear).
//
// Al resumen se le ADJUNTA SIEMPRE el estado real del cliente leído de la base. Es un solo punto
// —todos los tickets pasan por aquí— y por eso el sello no se puede olvidar en un camino nuevo.
//
// Sin esto, el ticket es la redacción de un LLM ascendida a orden de trabajo: el #56 mandó a un
// operador a confirmar la cancelación de "5 cilindros amarillos" que nunca existieron. Ver
// ticketconestado.go.
func (a *Agent) crearTicketSoporte(from, motivo, resumen string) int64 {
	return notify.ReportarFallo(a.cfg, a.store, from, motivo, a.resumenConEstado(from, resumen))
}

// HandleVerification procesa el código OTP que el cliente envió por WhatsApp.
// Valida el código contra el backend. Devuelve (respuesta, retomarPedido):
//   - Si el código es inválido, devuelve el aviso y retomarPedido=false.
//   - Si es válido y NO hay pedido en pausa, devuelve un saludo y retomarPedido=false.
//   - Si es válido y HAY pedido en pausa, devuelve ("", true): el llamador debe retomar el
//     pedido con ResumeOrder para que la IA redacte la confirmación final.
func (a *Agent) HandleVerification(from, codigo string) (string, bool) {
	account, ok := a.store.GetPendingVerification(from)
	if !ok {
		return "", false
	}
	if err := a.gr.ValidateVerificationCode(account.JWT, codigo); err != nil {
		return "El código que ingresaste no es válido o ya expiró. Revisa tu correo (incluye spam). 📩", false
	}
	a.store.ClearPendingVerification(from)

	if draft, hay := a.store.GetOrderDraft(from); hay && draft.Cantidad > 0 {
		return "", true // hay pedido pendiente: el llamador lo retoma
	}
	return "¡Código verificado correctamente ✅! Tu cuenta ya está activa. Cuéntame, ¿qué cilindro " +
		"necesitas y cuántos? 😊", false
}

// ResumeOrder retoma el pedido que quedó en pausa esperando el OTP, ahora que el cliente
// ya está verificado. Concreta el pedido por el flujo normal (registrar_pedido) y deja que
// la IA redacte la confirmación al cliente. Es determinista: no depende de que la IA
// "recuerde" el color/cantidad, porque los toma del draft guardado.
func (a *Agent) ResumeOrder(ctx context.Context, from string) (Resultado, error) {
	draft, ok := a.store.GetOrderDraft(from)
	if !ok || draft.Cantidad <= 0 {
		return Resultado{Texto: "¡Tu cuenta ya está verificada ✅! Cuéntame, ¿qué cilindro necesitas y cuántos?"}, nil
	}
	a.store.ClearOrderDraft(from)

	// Mensaje sintético (en nombre del cliente) para que la IA llame a registrar_pedido con
	// el pedido ya conocido y redacte la respuesta con su estilo. Así el pedido se concreta
	// de forma determinista y el texto final sale natural.
	synthetic := fmt.Sprintf("Ya validé mi código de verificación. Procede a registrar mi pedido: "+
		"%d cilindro(s) color/marca %s. Ya compartí mi ubicación antes.", draft.Cantidad, draft.Color)
	return a.HandleMessage(ctx, from, synthetic)
}

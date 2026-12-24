// Respuestas a MENÚS CERRADOS resueltas en código, sin pasar por el modelo.
//
// Cuando el cliente toca un botón, su respuesta es un conjunto cerrado: no hay nada que
// interpretar. Dejar que el modelo decida si llama a la herramienta correcta es la misma
// fragilidad que ya explotó tres veces (dirección, entrega agendada, OTP) y que hoy resuelven
// ConfirmarDireccion, ConfirmarProgramado y HandleVerification. Esto generaliza ese patrón a
// los menús que TODAVÍA dependen del modelo, antes de que fallen en producción.
//
// Regla común a todos los interceptores de este archivo: si el cliente responde algo que NO es
// una de las opciones (pregunta, reclamo, saludo, "esperar pero hasta las 6"), devuelven
// manejado=false y el mensaje sigue su curso normal hacia el modelo. Nunca interpretan de más.
package agent

import (
	"fmt"
	"log"
	"strconv"
	"strings"

	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/notify"

	"google.golang.org/genai"
)

// Botones del menú de repetir pedido. Viven aquí (y no en el prompt) para que el interceptor
// y el modelo usen exactamente el mismo texto: si cambia, cambia en un solo sitio.
const (
	BotonRepetirPedido = "Repetir lo mismo"
	BotonCambiarPedido = "Cambiar el pedido"
)

// ResponderMenuEspera resuelve la respuesta del cliente al menú "¿Deseas esperar?" que se le
// muestra cuando no hay repartidor cerca. Es el más urgente de los menús sin resolver: si el
// modelo no llama a esperar_conductor, el cliente que contestó "Esperar" se queda sin búsqueda
// de repartidor y sin gas, creyendo que lo están atendiendo.
//
// "Programar" antes NO se resolvía aquí porque hacía falta que el cliente ESCRIBIERA una hora, y
// eso era una conversación. Ahora se le ofrecen horas como botones (ver horasmenu.go), así que
// también se resuelve en código: el cliente toca y listo.
func (a *Agent) ResponderMenuEspera(from, texto string) (string, bool) {
	if _, hayEspera := a.store.GetPendingWait(from); !hayEspera {
		return "", false
	}
	// Lo último que se le preguntó es el cambio de color (el del camión de respaldo o el que
	// apareció durante la espera): su "sí" / "no" es para ESE menú, que resuelve
	// ResponderCambioColor. Este va antes en el webhook y sin esto un "no" cancelaba la espera.
	if _, hayCambio := a.store.GetPendingColorSwap(from); hayCambio {
		return "", false
	}
	respuesta := normalizarRespuesta(texto)
	// Lo mismo con "¿Quieres que guarde esta ubicación?" (08/12): su botón "No, gracias" (o un "no")
	// es para ESE menú, que resuelve ResponderGuardarUbicacion. Este va antes en el webhook y, sin
	// esto, el "No, gracias" CANCELABA la búsqueda de repartidor: el 01/12 y el 05/12 dos clientes
	// perdieron su pedido por no querer guardar la dirección. Un "Cancelar" explícito sí cancela.
	if _, hayGuardar := a.store.GetPendingGuardarUbicacion(from); hayGuardar &&
		(respuesta == normalizarRespuesta(BotonNoGuardar) || respuestasNegativas[respuesta]) &&
		!pideCancelarPedido(texto) {
		return "", false
	}

	switch {
	case respuesta == "esperar" || respuesta == "seguir buscando" || respuestasAfirmativas[respuesta]:
		log.Printf("[menu-espera] %s aceptó esperar; se arranca la búsqueda en código", from)
		// Ya contestó: se libera la marca para que la SIGUIENTE ronda pueda volver a
		// preguntarle. Sin esto acepta una vez y nunca más se le consulta — es lo que le pasó a
		// Carlos el 23/09 (ver rondasespera.go).
		a.liberarRespuestaDeEspera(from)
		a.esperarConductor(from) // arranca startWaitForDriver; su texto es para el modelo
		// El plazo va EXPLÍCITO y sale de la config, no quemado. Decir solo "te aviso apenas se
		// asigne" y volver a preguntarle a los pocos segundos se lee como un bot roto: le pasó a
		// Edison el 25/09, que recibió la misma pregunta tres veces en 56 segundos.
		respuesta := fmt.Sprintf("¡Perfecto! 🚚 Sigo buscando un repartidor para ti. Te aviso por "+
			"aquí en cuanto se asigne; si no aparece ninguno, te escribo en unos %d minutos. "+
			"Quédate atento 😊", int(duracionDeLaRonda(a.cfg).Minutes()))
		// Al historial, por lo mismo que la rama de cancelar: si el cliente escribe mientras
		// espera, el modelo tiene que saber que ya aceptó esperar y no volver a ofrecerle el menú.
		a.store.AppendUser(from, texto)
		a.store.AppendModel(from, respuesta)
		return respuesta, true

	case respuesta == "cancelar" || esNegativa(respuesta) || pideCancelarPedido(texto):
		return a.cancelarLaEspera(from, texto), true

	case respuesta == "programar" || respuesta == "reprogramar" || respuesta == "programar entrega":
		// Antes esto se dejaba al modelo porque hacía falta que el cliente ESCRIBIERA una hora.
		// Ahora se le ofrecen las horas disponibles como botones (calculadas en código, ver
		// horasmenu.go), así que el cliente solo toca. Si no hay horas que ofrecer, cae al
		// modelo como siempre.
		log.Printf("[menu-espera] %s eligió programar; se le ofrecen horas", from)
		if reply, manejado := a.OfrecerHorasParaProgramar(from); manejado {
			return reply, true
		}
		return "", false
	}

	// Una pregunta, o cualquier otra cosa: la atiende el modelo.
	return "", false
}

// BotonesCalificacion son las cinco notas como botones tappables.
//
// Se le pedía al cliente ESCRIBIR un número del 1 al 5: abrir el teclado para elegir entre cinco
// valores fijos, que es el caso de libro para un menú. Y es el mensaje que más clientes reciben
// —uno por cada entrega—, así que cada paso de más son calificaciones que no llegan.
//
// El texto incluye el número además de las estrellas: WhatsApp devuelve el título EXACTO del
// botón, así que el número es lo que hace la respuesta inequívoca al interpretarla.
func BotonesCalificacion() []string {
	return []string{"⭐⭐⭐⭐⭐ 5", "⭐⭐⭐⭐ 4", "⭐⭐⭐ 3", "⭐⭐ 2", "⭐ 1"}
}

// estrellasDeRespuesta saca la nota (1-5) de lo que respondió el cliente, sea el número escrito
// ("4") o el título del botón ("⭐⭐⭐⭐ 4"). Devuelve 0 si no es una calificación.
//
// Se acepta escrito Y tappado a propósito: el menú puede no salir (WhatsApp falla, el cliente usa
// un cliente viejo) y en ese caso el respaldo le pide escribir el número. Las dos formas tienen
// que funcionar siempre.
func estrellasDeRespuesta(texto string) int {
	t := strings.TrimSpace(texto)
	// Botón: el título termina en el número, tras las estrellas.
	if strings.HasPrefix(t, "⭐") {
		t = strings.TrimSpace(strings.ReplaceAll(t, "⭐", ""))
	}
	n, err := strconv.Atoi(t)
	if err != nil || n < 1 || n > 5 {
		return 0
	}
	return n
}

// ResponderCalificacion registra la calificación del repartidor cuando el cliente toca un botón de
// estrellas o responde con un número del 1 al 5 y nada más. Si escribe algo más ("5 muy amable",
// "le pongo 4 pero llegó tarde"), se deja al modelo: ahí hay un comentario que vale la pena guardar.
func (a *Agent) ResponderCalificacion(from, texto string) (string, bool) {
	rating, hay := a.store.GetPendingRating(from)
	if !hay || rating.PedidoID <= 0 {
		return "", false
	}
	n := estrellasDeRespuesta(texto)
	if n == 0 {
		return "", false
	}
	// Si el cliente ya eligió color y le acabamos de preguntar CUÁNTOS, ese "2" es la cantidad
	// de su pedido nuevo, no una nota al repartidor de hace horas (la calificación pendiente
	// vive 24h). Interceptarlo le respondía "¡gracias por calificar!" a quien pedía gas.
	if p, hay := a.store.GetPedidoEnCurso(from); hay && p.Color != "" && p.Cantidad < 1 {
		return "", false
	}

	log.Printf("[menu-calificacion] %s calificó con %d; se registra en código", from, n)
	// calificarConductor limpia el pendiente en todos los caminos y su texto está escrito para
	// el modelo; aquí redactamos el del cliente según haya salido bien o mal.
	// Turno propio y desechable: este camino es un INTERCEPTOR (resuelve en código y contesta
	// sin pasar por el modelo), así que no hay un turno del agente al que marcarle nada. La
	// invariante del turno colgado no corre aquí; ver turnocolgado.go.
	salida := a.calificarConductor(&turno{}, from, map[string]any{"estrellas": n})
	// La invitación a guardarnos en contactos cierra el ciclo (ver guardarcontacto.go): es el
	// momento de más buena voluntad del cliente y el único en que pedirle algo no interrumpe nada.
	if strings.Contains(salida, "registrada con éxito") {
		return fmt.Sprintf("¡Gracias por calificar a %s con %d/5! 🙌 Tu opinión nos ayuda muchísimo.\n\n%s",
			rating.Conductor, n, MensajeGuardarContacto()), true
	}
	// No se pudo registrar (backend caído, cuenta sin credenciales): se agradece igual. El
	// cliente no tiene por qué enterarse de un problema nuestro que no le afecta.
	return "¡Gracias por tu calificación! 🙌\n\n" + MensajeGuardarContacto(), true
}

// pideRepetirPedido detecta que el cliente pide su pedido de siempre ESCRIBIENDO, sin tocar el
// botón: "como el último pedido", "lo de siempre", "repite mi pedido". Nació del caso de David
// (10/09): canceló, escribió "Como el último pedido" tres veces, y como el interceptor solo
// aceptaba el texto exacto del botón, el mensaje fue al modelo — que afirmó el pedido sin
// registrarlo, y el rescate no tenía ficha (la cancelación la limpia) ni miraba el LastOrder.
// Resultado: cuatro "tuve un problema al registrar tu pedido" falsos seguidos.
//
// La intención de repetir es un conjunto casi cerrado, como un botón dicho con palabras: por
// eso se resuelve aquí y no en el modelo. Lo que NO es inequívoco sigue al modelo.
func pideRepetirPedido(texto string) bool {
	// Una PREGUNTA nunca es la orden de repetir: "¿cómo va mi último pedido?" consulta el
	// estado, y "¿me repites el precio?" pide información. Interceptarlas registraría un pedido
	// que nadie hizo.
	if strings.ContainsAny(texto, "?¿") {
		return false
	}
	// afirmaSecuencia tolera palabras intercaladas ("repíteme por favor el pedido") y descarta
	// negaciones ("ya no quiero lo mismo de siempre").
	return afirmaSecuencia(texto, [][]string{
		{"repetir", "pedido"}, {"repite", "pedido"}, {"repiteme", "pedido"},
		{"repetir", "lo", "mismo"}, {"repite", "lo", "mismo"},
		{"como", "el", "ultimo", "pedido"}, {"como", "mi", "ultimo", "pedido"},
		{"como", "la", "ultima", "vez"}, {"igual", "que", "la", "ultima", "vez"},
		{"lo", "mismo", "de", "la", "ultima"}, {"lo", "mismo", "que", "la", "ultima"},
		{"lo", "mismo", "de", "siempre"}, {"lo", "de", "siempre"},
		{"pedido", "de", "siempre"}, {"quiero", "lo", "mismo"},
		{"mandame", "lo", "mismo"}, {"enviame", "lo", "mismo"},
	}, 2)
}

// ultimoMenuDeRepetir es el texto del ÚLTIMO mensaje del bot si fue el menú de repetir (con el botón "Repetir lo
// mismo"). Solo el último: un "sí" contesta lo último que se le preguntó, no algo de hace tres mensajes.
func ultimoMenuDeRepetir(historial []*genai.Content) (string, bool) {
	for i := len(historial) - 1; i >= 0; i-- {
		c := historial[i]
		if c == nil || c.Role != "model" {
			continue
		}
		for _, p := range c.Parts {
			if p != nil && strings.Contains(p.Text, BotonRepetirPedido) {
				return p.Text, true
			}
		}
		return "", false
	}
	return "", false
}

// esLoMismo: "lo mismo", "eso", "igual", "lo de siempre" como respuesta al menú de repetir.
func esLoMismo(texto string) bool {
	switch normalizarRespuesta(texto) {
	case "lo mismo", "el mismo", "lo mismo porfa", "lo mismo por favor", "si lo mismo", "eso", "igual",
		"lo de siempre", "lo mismo de siempre", "repetir", "repite":
		return true
	}
	return false
}

// menuNombraDestino: el menú de repetir ya le dijo a dónde ("a tu Casa", "a Benigno Vázquez").
func menuNombraDestino(menu string, last conversation.LastOrder) bool {
	m := normalizarRespuesta(menu)
	for _, d := range []string{last.Alias, last.Direccion, last.Destino()} {
		d = normalizarRespuesta(d)
		if len(d) >= 3 && d != "whatsapp" && strings.Contains(m, d) {
			return true
		}
	}
	return false
}

// ResponderRepetirPedido resuelve el menú "¿Deseas lo mismo de la última vez?". Si el cliente
// acepta —tocando el botón O pidiéndolo con palabras (ver pideRepetirPedido)—, el pedido
// anterior se carga en la ficha EN CÓDIGO y solo se le pide la ubicación: no depende de que el
// modelo recuerde qué pidió la última vez ni de que lo transcriba bien.
//
// "Cambiar el pedido" NO se resuelve aquí: a partir de ahí es una conversación normal (qué
// color, cuántos) y le toca al modelo.
func (a *Agent) ResponderRepetirPedido(from, texto string) (string, bool) {
	menu, hayMenu := ultimoMenuDeRepetir(a.store.History(from))
	if normalizarRespuesta(texto) != normalizarRespuesta(BotonRepetirPedido) && !pideRepetirPedido(texto) {
		// Dora, 24/12: al menú "¿Deseas lo mismo de la última vez: 1 AMARILLO a tu Casa?" contestó "Si" y
		// después "Lo mismo", escritos; el código solo reconocía el botón y el modelo le pidió la ubicación dos
		// veces. Un sí suelto vale como el botón SOLO si lo último que le preguntamos fue ESE menú.
		if !hayMenu || !(respuestasAfirmativas[normalizarRespuesta(texto)] || esLoMismo(texto)) {
			return "", false
		}
	}
	last, hay := a.store.GetLastOrder(from)
	if !hay || last.Cantidad < 1 || last.Color == "" {
		// No hay nada que repetir: que el modelo lo lleve por el flujo normal.
		return "", false
	}
	// Con un pedido VIVO no se repite nada en código: registrar chocaría con la idempotencia y
	// acabaría en un "inconveniente técnico" falso con ticket. Puede ser el cliente preguntando
	// por su pedido en curso o queriendo agregarle algo: eso es conversación y le toca al modelo.
	if a.tienePedidoVivo(from) {
		return "", false
	}

	// TODAS las líneas del pedido anterior, no solo la primera: un último pedido multicolor
	// (C1) se repite completo. La última línea queda como "en curso" y el resto en Items,
	// igual que si el cliente las hubiera dicho.
	lineas := last.ItemsDelPedido()
	ficha := conversation.PedidoEnCurso{Flujo: conversation.FlujoInmediato}
	ficha.Color, ficha.Cantidad = lineas[len(lineas)-1].Color, lineas[len(lineas)-1].Cantidad
	ficha.Items = append(ficha.Items, lineas[:len(lineas)-1]...)

	log.Printf("[menu-repetir] %s repite su último pedido en código: %s", from, describirPedido(last))
	a.store.SetPedidoEnCurso(from, ficha)

	if _, hayUbicacion := a.store.GetLocation(from); !hayUbicacion {
		// Sabemos a dónde fue la última vez: se le PREGUNTA si va al mismo sitio, con el menú de
		// siempre [Sí, la misma / Otra dirección] (24/12, Jorge: tocó "Repetir lo mismo" y aun así
		// se le pidió la ubicación, a la misma casa de siempre). Con "Sí, la misma" se registra
		// (ConfirmarDireccion); con "Otra dirección" se borra y se le pide la de hoy. Preguntar
		// sigue siendo la regla: lo que cambia es que no tiene que mandarla si es la misma.
		if last.Latitude != 0 && last.Longitude != 0 && last.Destino() != "" {
			a.store.SetLocation(from, last.Latitude, last.Longitude)
			if d, ok := a.direccionGuardadaParaOfrecer(from, last.Latitude, last.Longitude); ok && textoDeLaDireccion(d) != "" {
				a.store.SetDireccionTexto(from, textoDeLaDireccion(d)) // "Isabel la Católica", no el relleno
			} else if strings.TrimSpace(last.Direccion) != "" && !conversation.EsTextoDeRelleno(last.Direccion) {
				a.store.SetDireccionTexto(from, last.Direccion)
			}
			// El menú ya le nombró el destino ("… 1 AMARILLO a tu Casa?") y dijo que sí: esa dirección quedó
			// confirmada, se registra sin preguntarle otra vez.
			if hayMenu && menuNombraDestino(menu, last) {
				log.Printf("[menu-repetir] %s: dijo que sí a repetir a %q; se registra ahí", from, last.Destino())
				t := &turno{}
				a.runTool(t, from, "registrar_pedido", argsDeLineas(lineas, map[string]any{"direccion_confirmada": true}))
				a.store.AppendUser(from, texto)
				if t.menuSent {
					return "", true
				}
				respuesta := a.mensajeDelPedido(t, from)
				a.store.AppendModel(from, respuesta)
				return respuesta, true
			}
			t := &turno{}
			if _, ok := a.pedirConfirmacionDireccionLineas(t, from, lineas); ok {
				log.Printf("[menu-repetir] %s: se le pregunta si va a la misma dirección de la última vez", from)
				a.store.AppendUser(from, texto)
				return "", true
			}
			a.store.ClearLocation(from) // no salió el menú: como antes, se le pide la ubicación
		}
		// Sin ubicación en curso hay que pedírsela igual, aunque sepamos a dónde fue la última
		// vez: la guardada puede ser vieja y el cliente estar en otro lado. Se nombra el destino
		// anterior para que entienda por qué se la pedimos otra vez.
		texto := fmt.Sprintf("¡Listo! %s como la última vez 🙌 ", describeItems(lineas))
		if destino := last.Destino(); destino != "" {
			texto += fmt.Sprintf("La última vez te lo entregamos en %s. ¿Me ayudas con tu ubicación "+
				"de hoy? 📍 Así el repartidor más cercano llega directo a ti.", destino)
		} else {
			texto += "¿Me ayudas con tu ubicación? 📍 Así el repartidor más cercano llega directo a ti."
		}
		return texto, true
	}

	// Con ubicación y ficha completa ya no falta nada: se registra AQUÍ MISMO. Decirle "ya te
	// lo gestiono" y confiar en que el modelo lo registre en otro turno dejaría al cliente
	// esperando un pedido que nadie creó: es el error que este refactor viene a eliminar.
	// Se entra por runTool, igual que ConfirmarDireccion: es quien crea el ticket si falla.
	t := &turno{}
	salida := a.runTool(t, from, "registrar_pedido", argsDeLineas(lineas, nil))
	// El turno queda en el HISTORIAL (igual que ConfirmarProgramado): sin esto el modelo no se
	// entera de que el cliente pidió repetir ni de qué pasó, y en el siguiente mensaje contesta
	// como si no hubiera pasado nada.
	a.store.AppendUser(from, texto)
	if t.menuSent {
		// registrarPedido mandó un menú (p. ej. confirmar la dirección): ese menú ya salió.
		return "", true
	}
	respuesta := a.mensajeDelPedido(t, from)
	// Si NO se pudo registrar, el texto que devuelve la herramienta explica el motivo real
	// (fuera de horario, falta la cédula, catálogo caído). Se le da al modelo en el historial
	// para que la próxima respuesta sea coherente, en vez de un "inconveniente técnico" genérico.
	if !t.ultimoPedido.ok && !t.ultimoPedido.enEspera {
		a.store.AppendModel(from, respuesta+" [motivo interno: "+conversation.Recortar(salida, 200)+"]")
	} else {
		a.store.AppendModel(from, respuesta)
	}
	return respuesta, true
}

// cancelarLaEspera es lo que pasa cuando el cliente dice "Cancelar" mientras se le busca repartidor
// (botón del menú de espera, o "cancelar" escrito; ver también ResponderCancelacion). Si además
// tiene un pedido de verdad en camino, se cancela ESE; si no, se corta la búsqueda y el pedido
// queda como NO ASIGNADO. Devuelve el mensaje para el cliente (ya anotado en el historial).
func (a *Agent) cancelarLaEspera(from, texto string) string {
	log.Printf("[menu-espera] %s no quiso esperar; se cancela la espera en código", from)
	// La ronda se lee AQUÍ, antes de que cancelarEspera borre la espera: si no, al redactar
	// la respuesta ya no hay estado que consultar y todo el mundo recibe el mismo texto.
	yaHabiaEsperado := false
	if espera, hay := a.store.GetPendingWait(from); hay && espera.RondaEspera > 1 {
		yaHabiaEsperado = true
	}
	// ANTES DE NADA: ¿tiene un pedido de VERDAD en camino? Un cliente puede estar esperando
	// repartidor para un pedido nuevo y tener otro ya asignado de antes (o hecho desde la
	// app). Si lo hay, "Cancelar" tiene que cancelar ESE, que es lo que él entiende por
	// cancelar; cortar solo la espera lo dejaría con gas en camino que creía haber parado.
	if msg, hubo := a.cancelarPedidoVivoSiLoHay(from); hubo {
		a.cancelarEspera(from) // y además se corta la espera del pedido nuevo
		a.store.AppendUser(from, texto)
		a.store.AppendModel(from, msg)
		return msg
	}
	// Todavía NO se le ofreció esperar (ronda 0): no está cancelando la ESPERA, está cancelando el
	// PEDIDO. 15/12, Ana María: el bot le armó un pedido que no quería, dijo "No, ahora no" y
	// "Cancelar" al minuto, y terminó en No asignados con el ticket #385 "Pedido sin conductor" para
	// que el equipo la llamara a ofrecérselo. Se cierra la búsqueda sin ticket, como al programar.
	if espera, hay := a.store.GetPendingWait(from); hay && espera.RondaEspera == 0 {
		return a.cancelarBusquedaSinTicket(from, texto)
	}
	a.cancelarEspera(from) // deja el pedido como NO ASIGNADO y avisa al grupo
	// EL MENSAJE DICE LO QUE DE VERDAD PASÓ. El 15/09 QA pulsó "Cancelar" y el bot contestó
	// "Entendido 🙏" a secas: sonaba a cancelado, pero el pedido había quedado en la cola de
	// No asignados, donde el equipo lo llama para ofrecérselo. Dos horas y media después
	// seguía ahí. Llamar a alguien que cree haber cancelado es peor que no llamarlo.
	// A quien YA ESPERÓ se le despide distinto: no se arrepintió, se quedó sin gas por algo
	// nuestro. Ofrecerle otra vez agendar suena a insistencia después de media hora de
	// espera fallida; lo que corresponde es agradecerle y dejar la puerta abierta.
	var respuesta string
	if yaHabiaEsperado {
		respuesta = MensajeDespedidaTrasCancelar()
	} else {
		respuesta = fmt.Sprintf("Listo, ya no te busco repartidor 🙏. Dejé tu pedido anotado por si "+
			"quieres retomarlo, y si prefieres puedo agendarte la entrega para más tarde: atendemos "+
			"%s, dime a qué hora te viene bien. Y si ya no lo necesitas, aquí estoy cuando "+
			"me busques 😊", a.textoHorario())
	}
	// El turno queda en el HISTORIAL. Sin esto el modelo no se entera de que el cliente
	// canceló la espera: el 15/09, dos horas después, le volvió a ofrecer esperar o programar
	// un pedido que ya no estaba en curso, porque para él ese turno nunca ocurrió.
	a.store.AppendUser(from, texto)
	a.store.AppendModel(from, respuesta)
	return respuesta
}

// cancelarBusquedaSinTicket corta la búsqueda de repartidor de quien cancela su pedido antes de
// que se le ofrezca esperar: se cierra en el backend (no queda en No asignados ni abre ticket) y se
// le dice la verdad. Ver cancelarLaEspera.
func (a *Agent) cancelarBusquedaSinTicket(from, texto string) string {
	log.Printf("[cancelacion] %s canceló antes de que se le ofreciera esperar; se cierra la búsqueda sin ticket", from)
	a.cerrarEsperaYBusqueda(from, "el cliente canceló su pedido")
	a.cerrarCicloDeConversacion(from, "el cliente canceló su pedido mientras se buscaba repartidor")
	QuitarPorConfirmar(from)
	notify.Default.CerrarTarjeta(from, a.nombreDe(from), true)
	msg := "Listo, cancelé tu pedido 🙏 y ya no te busco repartidor: no te llegará nada. Cuando necesites " +
		"tu gas, aquí estoy 😊"
	a.store.AppendUser(from, texto)
	a.store.AppendModel(from, msg)
	return msg
}

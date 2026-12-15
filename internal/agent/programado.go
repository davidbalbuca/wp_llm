// Entregas PROGRAMADAS: agendar una entrega para más tarde (fuera de horario o a pedido del
// cliente), cancelarla, y las reglas de horario laboral. La confirmación a la hora pactada la
// maneja confirmacion.go; aquí vive el agendado y sus candados de hora.
package agent

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"wp-llm-gas/internal/conversation"
)

// registrarPedido ejecuta la secuencia real de georoutes: mapea el color a IDs de
// producto, asegura la cuenta del cliente, hace login, registra la dirección desde la
// ubicación de WhatsApp y crea el pedido. Devuelve un texto para que el modelo responda.
// programarEntrega agenda una entrega para una hora dentro del horario laboral y de la ventana
// de 24h de WhatsApp. El scheduler (main.go) le escribirá al cliente a esa hora para confirmar
// y ahí se registra el pedido real (registrar_pedido).
func (a *Agent) programarEntrega(from string, args map[string]any) string {
	// REGLA DURA, espejo de la de registrarPedido: DENTRO del horario no se programa salvo que
	// el cliente pida otra hora explicitamente (viene 'hora' en los argumentos). Sin esto, el
	// modelo programaba entregas para el dia siguiente estando el servicio activo.
	// CANDADO DURO: si el cliente esta CONFIRMANDO una entrega que ya tenia agendada, jamas se
	// vuelve a programar. Paso en produccion el 27/08 con una clienta real: confirmo a las 06:03
	// la entrega del dia anterior, no habia conductor, y el bot la reprogramo para el dia
	// siguiente. Ya habia esperado un dia entero; mandarla a esperar otro es el peor final
	// posible. Si no hay repartidor, se le ofrece ESPERAR o CANCELAR, nunca reagendar.
	if _, confirmando := a.store.GetConfirmingSchedule(from); confirmando {
		return "El cliente está CONFIRMANDO una entrega que ya tenía agendada: NO se puede volver " +
			"a programar, ya esperó su turno. Usa registrar_pedido. Si no hay repartidor disponible, " +
			"ofrécele ESPERAR o CANCELAR, pero NUNCA reagendar para otro día."
	}
	// Una sola entrega agendada viva por cliente. El 14/11 Pao agendó 2 BLANCO a las 07:00, dijo
	// "Gracias" y el modelo volvió a llamar programar_entrega: quedaron #64 y #65 iguales, a las
	// 07:00 le llegaron dos avisos, y la segunda siguió pidiéndole confirmación con el pedido ya
	// en camino.
	if a.store.TieneProgramacionViva(from) {
		log.Printf("[schedule] %s ya tiene una entrega agendada viva; no se crea otra", from)
		return "El cliente YA tiene una entrega programada pendiente: NO se creó otra. Confírmale la " +
			"que ya tiene. Si quiere cambiar la hora, el color o la cantidad, primero cancélala con " +
			"cancelar_programacion y después vuelve a programar."
	}

	// Excepcion: si el pedido quedo en espera por FALTA DE CONDUCTORES, programar SI es valido
	// aunque estemos dentro del horario (lo pidio el jefe el 26/08): se puede reagendar para mas
	// tarde el mismo dia o para el dia siguiente, dentro del horario y de las 24 h.
	_, esperandoConductor := a.store.GetPendingWait(from)
	if a.dentroDeHorario(time.Now().In(zonaEcuador)) && strings.TrimSpace(str(args["hora"])) == "" &&
		!esperandoConductor {
		desde, hasta := a.horarioDeHoy(time.Now().In(zonaEcuador))
		return "ESTAMOS DENTRO DEL HORARIO (hoy de " + desde + " a " + hasta + "): " +
			"no se programa nada porque el servicio está ACTIVO ahora. Usa registrar_pedido para tomar el " +
			"pedido de una vez. Solo programa si el cliente pidió EXPRESAMENTE otra hora."
	}
	cantidad := toInt(args["cantidad"])
	if cantidad <= 0 {
		return "Falta una cantidad válida de cilindros. Pregúntale al cliente cuántos desea."
	}
	loc, hasLoc := a.store.GetLocation(from)
	if !hasLoc {
		return "Aún no tengo la ubicación del cliente y es obligatoria para programar. Pídele que comparta su " +
			"ubicación de WhatsApp 📎."
	}

	identificacion := strings.TrimSpace(str(args["identificacion"]))
	nombres := conversation.NombreSiSirve(str(args["nombres"]))
	if perfil, ok := a.store.GetProfile(from); ok {
		if identificacion == "" {
			identificacion = perfil.Identificacion
		}
	}
	// Cédula opcional (04/10). El nombre: el que dio, o el de su WhatsApp si sirve como nombre.
	// Igual que en registrar_pedido.
	if nombres == "" {
		nombres = conversation.NombreUsable(a.store, from)
	}
	if nombres == "" {
		return instruccionPedirNombre("NO se agendó todavía")
	}

	// COMPUERTA de protección de datos, igual que en registrar_pedido: agendar también guarda los
	// datos del cliente, así que sin autorización tampoco se puede. Ver consentimiento.go.
	if a.consentimientoNiega(from) {
		log.Printf("[consentimiento] %s: se bloquea programar_entrega, sin autorización de datos", from)
		return a.instruccionSinConsentimiento(from, "NO se agendó nada")
	}
	a.sincronizarConsentimiento(from, identificacion)

	// CANDADO DURO: la hora tiene que haberla dicho EL CLIENTE, no el modelo. El prompt ya pedía
	// "deja que el cliente escriba la hora", y aun así el 02/09 un cliente compartió su ubicación
	// a las 22:49 y el bot le agendó una entrega para las 06:00 que él nunca pidió: como era
	// cliente conocido, la cédula y el nombre salían del perfil, la cantidad y el color ya
	// estaban del menú, y la hora se la inventó el modelo. Todas las validaciones pasaban.
	// Al día siguiente le llegó la confirmación de una entrega fantasma y terminó escribiendo
	// "deberías arreglar esto porque generas confusión en las personas".
	//
	// La hora se toma con tolerancia, en tres pasos, para NO hacerle repetir al cliente lo que ya
	// dijo (pasó con María Elena el 05/09: dijo "6h30" y "18:30 pm" y el bot le pidió confirmar la
	// hora tres veces porque el formato estricto no la entendía):
	//   1) lo que el modelo pasó en args, tal cual (HH:MM).
	//   2) si no es HH:MM estricto, se interpreta ("6h30", "7 pm", "a las 18") con extraerHora.
	//   3) si el modelo no pasó nada usable, se busca la hora que el CLIENTE ya escribió.
	// Programar es un COMPROMISO, así que la hora tiene que venir del cliente: por eso el paso 3
	// mira el message_log (lo que de verdad se recibió), no algo inventado por el modelo.
	horaTxt := strings.TrimSpace(str(args["hora"]))
	mins := parseHoraHHMM(horaTxt)
	if mins < 0 {
		if h := extraerHora(horaTxt); h != "" {
			horaTxt, mins = h, parseHoraHHMM(h)
		}
	}
	if mins < 0 {
		if h := a.horaPedidaPorCliente(from); h != "" {
			horaTxt, mins = h, parseHoraHHMM(h)
		}
	}
	if mins < 0 {
		return fmt.Sprintf("El cliente aún no ha dicho a qué hora quiere su entrega (no inventes una tú). "+
			"Pregúntale si desea PROGRAMAR y dile que atendemos %s; apenas te diga una hora, "+
			"agéndala sin volver a preguntar.", a.textoHorario())
	}
	ahora := time.Now().In(zonaEcuador)
	dia := strings.ToLower(strings.TrimSpace(str(args["dia"])))
	esManana := dia == "manana" || dia == "mañana"
	// La hora de cierre es la del día de la ENTREGA: un domingo a las 19:30 se puede agendar para
	// el lunes a las 20:00 aunque el domingo cierre a las 19:00.
	diaEntrega := ahora
	if esManana {
		diaEntrega = ahora.Add(24 * time.Hour)
	}
	// Con el horario del BACKEND para ese día (14/10, Juan): si el panel cambia el domingo, esto
	// lo sigue sin tocar el bot.
	ini, fin := a.minutosDeHoy(diaEntrega)
	desdeEntrega, finEntrega := minutosAHora(ini), minutosAHora(fin)
	// Horario de entregas CERRADO en ambos extremos [ini, fin]: la hora de cierre es válida para
	// AGENDAR. Antes era `mins >= fin` (exclusivo), así que "7 de la noche" == 19:00 == la hora de
	// cierre que el bot anuncia ("atendemos de 07:00 a 19:00, apenas me digas una hora la agendo")
	// se rechazaba por "fuera de horario": ofrecer un límite y negarlo al tomarlo (C6, 30-sep). El
	// gate de pedidos INMEDIATOS (dentroDeHorario, `mins < fin`) sigue siendo exclusivo a propósito:
	// mira la hora ACTUAL, y a las 19:00 en punto ya no hay margen para despachar ahora.
	// Horas desconocidas (respaldo ilegible, ver minutosDeHoy): no se rechaza la hora del cliente.
	if ini >= 0 && fin >= 0 && (mins < ini || mins > fin) {
		return fmt.Sprintf("Esa hora está fuera del horario de entregas de ese día (%s a %s). Pídele al "+
			"cliente una hora dentro del horario.", desdeEntrega, finEntrega)
	}

	target := time.Date(ahora.Year(), ahora.Month(), ahora.Day(), mins/60, mins%60, 0, 0, zonaEcuador)
	if esManana {
		target = target.Add(24 * time.Hour)
	} else if !target.After(ahora) {
		// Esa hora YA PASO hoy. Antes se saltaba a mañana en silencio, y asi un cliente que
		// confirmaba a las 06:03 su entrega de las 06:00 terminaba reagendado para el dia
		// siguiente sin haberlo pedido. Ahora se le pregunta: el salto de dia lo decide el
		// cliente, no el codigo.
		return fmt.Sprintf("Las %s de HOY ya pasaron (son las %s). Preguntale al cliente si "+
			"quiere para mas tarde HOY (dile otra hora dentro del horario) o para MAÑANA a esa "+
			"misma hora. No decidas tu: que lo diga el.",
			target.Format("15:04"), ahora.Format("15:04"))
	}
	if target.Sub(ahora) > 24*time.Hour {
		return "Solo puedo programar entregas dentro de las PRÓXIMAS 24 HORAS. Dile eso al cliente con amabilidad " +
			"y pídele una hora más cercana."
	}

	contexto, disponible := a.catalog.Get()
	if !disponible || contexto == nil {
		return "No puedo consultar el catálogo en este momento. Pídele al cliente que intente más tarde."
	}
	colorNombre := strings.TrimSpace(str(args["color"]))
	producto, color, ok := findProductByColor(contexto.Products, colorNombre)
	if !ok {
		return fmt.Sprintf("El color/marca \"%s\" no está disponible. Colores disponibles: %s. "+
			"Pregúntale al cliente cuál desea.", colorNombre, availableColors(contexto.Products))
	}
	idtipopago, ok := defaultPaymentID(contexto.Payments)
	if !ok {
		return "No hay una forma de pago configurada en el sistema. Pídele al cliente que intente más tarde."
	}

	// Se actualiza el perfil SIN perder lo que ya tenía (el nombre de su perfil de WhatsApp, por ejemplo).
	perfilActual, _ := a.store.GetProfile(from)
	if identificacion != "" {
		perfilActual.Identificacion = identificacion
	}
	perfilActual.Nombres = nombres
	a.store.SetProfile(from, perfilActual)

	// El cliente se registra AL AGENDAR, no solo al confirmar. Antes sus datos vivian unicamente
	// en la base del bot hasta que confirmara: si algo fallaba en el camino (paso el 27/08 con
	// Ana Veronica Coronel), la persona habia dado cedula, nombre y ubicacion y NO figuraba en
	// ningun lado del sistema. Quien agenda ya es un cliente real aunque su entrega sea mañana.
	// WppGetOrCreateClient es get-or-create: si ya existe no lo duplica.
	if _, yaTiene := a.store.GetAccount(from); !yaTiene {
		if cuenta, err := a.gr.WppGetOrCreateClient(identificacion, nombres, from); err == nil && cuenta != nil {
			a.store.SetAccount(from, conversation.Account{Username: cuenta.Username, Password: cuenta.Password})
		} else if err != nil {
			// No se aborta la programacion por esto: la entrega igual queda agendada y al
			// confirmar se reintenta. Solo se deja constancia.
			log.Printf("[schedule] no se pudo registrar al cliente %s al agendar: %v", from, err)
		}
	}

	id := a.store.CreateScheduled(conversation.ScheduledOrder{
		Phone:          from,
		Identificacion: identificacion,
		Nombres:        nombres,
		IDCategoria:    producto.IDCategoria,
		IDProducto:     producto.IDProducto,
		IDColor:        color.ID,
		Cantidad:       cantidad,
		IDTipoPago:     idtipopago,
		ProductoNombre: producto.Nombre,
		ColorNombre:    color.Nombre,
		Latitude:       loc.Latitude,
		Longitude:      loc.Longitude,
		HoraPropuesta:  target.Unix(),
	})
	if id <= 0 {
		return "No se pudo guardar la programación. Discúlpate y pídele al cliente intentar de nuevo."
	}
	a.store.LogMessage(from, "system", fmt.Sprintf("📅 Entrega programada #%d: %d x %s %s para el %s",
		id, cantidad, producto.Nombre, color.Nombre, target.Format("02/01 a las 15:04")))
	// Si venia de una espera por falta de conductor, se cierra: el pedido ya quedo agendado y no
	// debe registrarse ademas como NO ASIGNADO cuando venza la espera.
	if esperandoConductor {
		// La busqueda del backend tambien se cierra. Si quedara abierta, el backend podria
		// asignarle un repartidor a un pedido que el cliente acaba de reagendar, y ademas el
		// cliente no podria hacer otro pedido: una busqueda abierta bloquea el siguiente.
		if w, hay := a.store.GetPendingWait(from); hay && w.IDBusqueda > 0 {
			a.cerrarBusquedaBackend(from, w.IDBusqueda)
		}
		a.store.ClearPendingWait(from)
	}

	etiquetaDia := "hoy"
	if target.Day() != ahora.Day() {
		etiquetaDia = "mañana"
	}
	return fmt.Sprintf("Entrega PROGRAMADA con éxito para %s a las %s. Confírmale al cliente que le escribiremos "+
		"a esa hora para confirmar y enviar su pedido de %d x %s color %s. Recuérdale estar atento al chat.",
		etiquetaDia, target.Format("15:04"), cantidad, producto.Nombre, color.Nombre)
}

// cancelarProgramacion borra la entrega agendada del cliente. Es la contraparte de
// programarEntrega: sin ella el modelo decia que cancelaba y la entrega seguia en pie.
func (a *Agent) cancelarProgramacion(from string) string {
	n := a.store.CancelScheduled(from)
	if n == 0 {
		return "El cliente no tiene ninguna entrega programada pendiente. Aclaraselo con amabilidad " +
			"y preguntale si quiere hacer un pedido ahora."
	}
	// La ficha muere con la programación: si no, la hora vieja se arrastra 24h y el próximo
	// pedido inmediato del cliente volvería a convertirse en una programación.
	a.store.ClearPedidoEnCurso(from)
	a.store.LogMessage(from, "system", "🗑️ Entrega programada cancelada por el cliente")
	return "Entrega programada CANCELADA. Confirmaselo al cliente y ofrecele hacer un pedido cuando lo necesite."
}

// dentroDeHorario indica si `t` cae dentro del horario de atención.
//
// El horario lo manda el BACKEND (la tabla que edita el panel, la misma que lee la app móvil);
// el .env de este bot es solo el respaldo. Ver horarioatencion.go para el por qué: eran dos
// fuentes con valores distintos y se contradecían en producción.
func (a *Agent) dentroDeHorario(t time.Time) bool {
	f, _ := a.horarioDelDia(t)
	if !f.abierto {
		return false
	}
	// Horas DESCONOCIDAS (respaldo con configuración ilegible): se atiende. Es la decisión que ya
	// estaba —un error de configuración no puede cerrar el negocio— y aquí conviene, porque la
	// alternativa es rechazar pedidos buenos. Lo que NO se hace sin horas es OFRECER horas
	// concretas: ver minutosDeHoy. Aceptar de más es recuperable; prometer de más, no.
	if f.desde < 0 || f.hasta < 0 {
		return true
	}
	mins := t.Hour()*60 + t.Minute()
	return mins >= f.desde && mins < f.hasta
}

// antesDelCierre indica si hoy se trabaja y `t` es anterior a la hora de cierre, aunque todavía
// no hayamos abierto. Es lo que mira la confirmación de una entrega agendada: su hora ya pasó el
// control de horario al agendarla, así que solo la frena que el día haya terminado.
func (a *Agent) antesDelCierre(t time.Time) bool {
	f, _ := a.horarioDelDia(t)
	if !f.abierto {
		return false
	}
	if f.hasta < 0 {
		return true
	}
	return t.Hour()*60+t.Minute() < f.hasta
}

// finDelDia es la hora de cierre ("HH:MM") del día de `t`, del horario del BACKEND (con el .env
// de respaldo): el domingo puede cerrar antes que el resto. "" si ese día no hay horas conocidas.
func (a *Agent) finDelDia(t time.Time) string {
	_, hasta := a.horarioDeHoy(t)
	return hasta
}

// rangoDeLaSemana es la apertura más temprana y el cierre más tarde de los días que se atiende,
// en minutos; (-1, -1) si no se conocen. Para validar una hora que puede ser de otro día.
func (a *Agent) rangoDeLaSemana() (int, int) {
	ini, fin := -1, -1
	ahora := time.Now().In(zonaEcuador)
	for d := 0; d < 7; d++ {
		f, _ := a.horarioDelDia(ahora.AddDate(0, 0, d))
		if !f.abierto || f.desde < 0 || f.hasta < 0 {
			continue
		}
		if ini < 0 || f.desde < ini {
			ini = f.desde
		}
		if f.hasta > fin {
			fin = f.hasta
		}
	}
	return ini, fin
}

// diasEnEspanol traduce los numeros ISO de dia a su nombre, para poder decirselo al cliente.
var diasEnEspanol = map[int]string{1: "lunes", 2: "martes", 3: "miércoles", 4: "jueves",
	5: "viernes", 6: "sábado", 7: "domingo"}

// diasLaborablesDelEnv son los dias que se trabaja segun BOT_DIAS_LABORABLES. Acepta "1-6" y
// "1,2,3": lo primero es lo comun y lo segundo permite un horario con huecos. Si la configuracion
// esta mal, se devuelven TODOS los dias: un error de configuracion no puede cerrar el negocio.
//
// RESPALDO: la fuente de verdad son los dias `abierto` del backend (diasAbiertos, en
// horarioatencion.go). Esto solo manda cuando el backend no pudo decirlo.
func (a *Agent) diasLaborablesDelEnv() map[int]bool {
	dias := map[int]bool{}
	texto := strings.TrimSpace(a.cfg.BotDiasLaborables)
	for _, parte := range strings.Split(texto, ",") {
		parte = strings.TrimSpace(parte)
		if desde, hasta, hayRango := strings.Cut(parte, "-"); hayRango {
			d, err1 := strconv.Atoi(strings.TrimSpace(desde))
			h, err2 := strconv.Atoi(strings.TrimSpace(hasta))
			if err1 == nil && err2 == nil {
				for i := d; i <= h; i++ {
					dias[i] = true
				}
			}
			continue
		}
		if d, err := strconv.Atoi(parte); err == nil {
			dias[d] = true
		}
	}
	if len(dias) == 0 {
		for i := 1; i <= 7; i++ {
			dias[i] = true
		}
	}
	return dias
}

// esDiaLaborableDelEnv dice si ESE dia se trabaja segun el .env. time.Weekday() pone el domingo
// en 0; los numeros de la configuracion son ISO (lunes=1, domingo=7), que es como los lee la
// gente. RESPALDO: lo que manda es `abierto` del backend (ver esDiaLaborable).
func (a *Agent) esDiaLaborableDelEnv(t time.Time) bool {
	iso := int(t.Weekday())
	if iso == 0 {
		iso = 7
	}
	return a.diasLaborablesDelEnv()[iso]
}

// esDiaLaborable dice si ESE dia se trabaja, segun el BACKEND (con el .env de respaldo). Es la
// que usa el resto del bot.
func (a *Agent) esDiaLaborable(t time.Time) bool {
	f, _ := a.horarioDelDia(t)
	return f.abierto
}

// textoDiasLaborables arma "lunes a sábado" (o la lista, si los dias no son seguidos) para
// decirselo al cliente. Toma los dias del BACKEND: si el panel abre el domingo, el mensaje lo
// dice sin que haya que tocar el bot.
func (a *Agent) textoDiasLaborables() string {
	return a.textoDiasAbiertos(time.Now().In(zonaEcuador))
}

// textoDiasLaborablesDelEnv es la version de respaldo, sobre BOT_DIAS_LABORABLES.
func (a *Agent) textoDiasLaborablesDelEnv() string {
	return textoDeDias(a.diasLaborablesDelEnv())
}

// textoDeDias arma el texto de un conjunto de días ISO: "lunes a sábado" o la lista.
func textoDeDias(dias map[int]bool) string {
	var nombres []string
	for i := 1; i <= 7; i++ {
		if dias[i] {
			nombres = append(nombres, diasEnEspanol[i])
		}
	}
	if len(nombres) == 0 {
		return "todos los días"
	}
	// Seguidos: "lunes a sábado". Con huecos: la lista entera, que es mas larga pero no miente.
	seguidos := true
	primero := -1
	ultimo := -1
	for i := 1; i <= 7; i++ {
		if !dias[i] {
			continue
		}
		if primero == -1 {
			primero = i
		} else if i != ultimo+1 {
			seguidos = false
		}
		ultimo = i
	}
	if seguidos && len(nombres) > 2 {
		return diasEnEspanol[primero] + " a " + diasEnEspanol[ultimo]
	}
	// Dos días, o con huecos: "martes y miércoles", "lunes, miércoles y viernes". Antes salía
	// "martes a miércoles" y "lunes, viernes" (15/12, al cliente que canceló).
	if len(nombres) == 1 {
		return nombres[0]
	}
	return strings.Join(nombres[:len(nombres)-1], ", ") + " y " + nombres[len(nombres)-1]
}

// cierreMasTarde es la hora de cierre más tardía de la semana ("HH:MM"), del backend.
func (a *Agent) cierreMasTarde() string {
	if _, fin := a.rangoDeLaSemana(); fin >= 0 {
		return minutosAHora(fin)
	}
	return a.cfg.BotHorarioFin
}

// textoHorario es el horario completo para decírselo al cliente: "lunes a domingo de 07:00 a
// 20:30", o, si algún día tiene otro horario, "lunes a sábado de 07:00 a 20:30 y domingo de 07:00
// a 19:00". Sale del horario del BACKEND, día por día (con el .env de respaldo).
func (a *Agent) textoHorario() string {
	ahora := time.Now().In(zonaEcuador)
	lunes := ahora.AddDate(0, 0, -((int(ahora.Weekday()) + 6) % 7))
	// Los días que se atiende, agrupados por su horario, en el orden de la semana.
	var horarios []string
	porHorario := map[string]map[int]bool{}
	for i := 0; i < 7; i++ {
		f, _ := a.horarioDelDia(lunes.AddDate(0, 0, i))
		if !f.abierto {
			continue
		}
		clave := ""
		if f.desde >= 0 && f.hasta >= 0 {
			clave = " de " + minutosAHora(f.desde) + " a " + minutosAHora(f.hasta)
		}
		if porHorario[clave] == nil {
			porHorario[clave] = map[int]bool{}
			horarios = append(horarios, clave)
		}
		porHorario[clave][i+1] = true
	}
	var partes []string
	for _, h := range horarios {
		partes = append(partes, textoDeDias(porHorario[h])+h)
	}
	if len(partes) == 0 {
		desde, hasta := a.horarioDeHoy(ahora)
		return "de " + desde + " a " + hasta
	}
	// Dos horarios se unen con "y"; con más, cada grupo de días ya puede llevar su propio "y"
	// ("lunes y viernes de 06:30 a 20:00"), así que se separan con punto y coma para que se lea.
	if len(partes) <= 2 {
		return strings.Join(partes, " y ")
	}
	return strings.Join(partes, "; ")
}

func contiene(lista []string, x string) bool {
	for _, v := range lista {
		if v == x {
			return true
		}
	}
	return false
}

// horaPedidaPorCliente busca en lo que el cliente escribió una hora del horario laboral y la
// devuelve como "HH:MM" (o "" si no hay). Es lo que permite forzar la programación cuando el
// modelo se saltó la herramienta: la hora la puso el cliente, no la inventamos.
//
// Reconoce las formas de la gente: "18:30", "6:30 pm", "a las 7", "6h30", "18h". Solo acepta
// horas DENTRO del horario laboral configurado, para no confundir "1 cilindro" o una cédula con
// una hora.
func (a *Agent) horaPedidaPorCliente(from string) string {
	// Lee la FICHA del pedido en curso, donde la hora se guardó en el momento en que el cliente
	// la dijo (ver encurso.go). Antes se barrían 40 mensajes del historial y se tomaba la última
	// hora encontrada, lo que confundía la hora de una entrega con cualquier número que sonara
	// a hora en la conversación.
	p, hay := a.store.GetPedidoEnCurso(from)
	if !hay || p.Flujo != conversation.FlujoProgramacion {
		return ""
	}
	return p.Hora
}

// franjaDelDia dice si el texto sitúa la hora en la mitad de la tarde/noche o en la de la
// mañana. Es lo que convierte "las 7 de la noche" en 19:00 y no en 07:00.
//
// Hace falta porque el ajuste de 12h miraba solo "pm"/"am" EN LETRAS, y en español casi nadie
// las escribe. El 25/09 un cliente pidió su gas "a las 7 de la noche" y quedó agendado a las
// 07:00 —doce horas antes— sin que nada fallara a la vista: 07:00 cae dentro del horario de
// atención, así que ninguna validación posterior lo atrapaba.
func franjaDelDia(t string) (tarde, manana bool) {
	// Basta la palabra: en un mensaje que ya trae una hora, "noche" y "tarde" no significan otra
	// cosa. Cubre "de la tarde", "en la noche", "por la tardecita"...
	tarde = strings.Contains(t, "tarde") || strings.Contains(t, "noche") ||
		strings.Contains(t, "pm") || strings.Contains(t, "p.m")
	manana = strings.Contains(t, "mañana") || strings.Contains(t, "manana") ||
		strings.Contains(t, "madrugada") || strings.Contains(t, "am") || strings.Contains(t, "a.m")
	// "mañana a las 7 de la noche": la franja manda sobre el día.
	if tarde {
		manana = false
	}
	return tarde, manana
}

// horaEnPalabras convierte "siete de la noche" en 7, o -1. Reutiliza numerosEscritos —la misma
// lista con la que se leen las cantidades— y solo se usa si no hay dígitos que leer.
func horaEnPalabras(t string) int {
	for _, palabra := range strings.Fields(t) {
		palabra = strings.Trim(palabra, ".,;:!¡?¿")
		if n, ok := numerosEscritos[palabra]; ok && n >= 1 && n <= 12 {
			return n
		}
	}
	return -1
}

// ajustarFranja aplica la mitad del día a una hora de 1..12. Fuera de ese rango no se toca: un
// "18 de la tarde" ya viene en formato 24h y sumarle 12 lo rompería.
func ajustarFranja(h int, tarde, manana bool) int {
	switch {
	case tarde && h < 12:
		return h + 12
	case manana && h == 12:
		return 0 // "12 de la mañana" es medianoche
	}
	return h
}

// extraerHora saca una hora "HH:MM" de un texto de chat, o "". Cubre "18:30", "6:30 pm",
// "a las 7", "6h30", "18h", "7 de la noche", "siete de la tarde" y "al mediodía". Los minutos
// por defecto son 00 cuando no se dicen.
func extraerHora(texto string) string {
	t := strings.ToLower(texto)
	// Mediodía y medianoche son horas exactas: no hay número que leer.
	if strings.Contains(t, "mediodia") || strings.Contains(t, "mediodía") {
		return "12:00"
	}
	if strings.Contains(t, "medianoche") {
		return "00:00"
	}
	pm, am := franjaDelDia(t)

	// Recorre el texto buscando el primer número que parezca hora (0..23), con minutos opcionales
	// tras ':' o 'h'.
	campos := strings.FieldsFunc(t, func(r rune) bool {
		return !(r >= '0' && r <= '9') && r != ':' && r != 'h'
	})
	for _, c := range campos {
		sep := strings.IndexAny(c, ":h")
		var hs, ms string
		if sep >= 0 {
			hs, ms = c[:sep], c[sep+1:]
		} else {
			hs = c
		}
		h, err := strconv.Atoi(hs)
		if err != nil || h < 0 || h > 23 {
			continue
		}
		m := 0
		if ms != "" {
			if mm, err := strconv.Atoi(ms); err == nil && mm >= 0 && mm < 60 {
				m = mm
			}
		}
		// Ajuste 12h -> 24h según la mitad del día (pm/am escritos o "de la tarde"/"de la noche").
		return fmt.Sprintf("%02d:%02d", ajustarFranja(h, pm, am), m)
	}

	// Sin dígitos, la hora puede venir en palabras ("siete de la noche"). Se exige la franja
	// porque un número suelto escrito no es una hora: "dos cilindros" no son las 02:00.
	if pm || am {
		if h := horaEnPalabras(t); h > 0 {
			return fmt.Sprintf("%02d:00", ajustarFranja(h, pm, am))
		}
	}
	return ""
}

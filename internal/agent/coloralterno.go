// Oferta de color alterno cuando el pedido falla por falta de conductor
// (specs/cobertura-y-color-alterno.md, Fase C).
//
// El flujo, decisión del dueño (08-sep): buscar lo que el cliente pidió → si no hay conductor,
// mirar las equivalencias configuradas en el panel → si alguna tiene conductor CON stock,
// ofrecer el cambio → sí = registrar en ese mismo turno → no = queda para gestión manual y se
// agradece. La oferta solo se hace si el backend confirmó un conductor real: ofrecer un color
// que también va a fallar es peor que no ofrecer nada.
package agent

import (
	"fmt"
	"log"
	"strings"
	"time"

	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
	"wp-llm-gas/internal/whatsapp"
)

// ofrecerColorAlterno consulta las alternativas y, si hay, manda el menú de cambio. Devuelve
// (texto para el modelo, true) si la oferta salió; (_, false) si no hay alternativas o algo
// falló — en ese caso el llamador sigue con el flujo de espera de siempre.
func (a *Agent) ofrecerColorAlterno(t *turno, from string, lat, lng float64,
	producto georoutes.Product, color georoutes.Color, cantidad int) (string, bool) {

	alternativas, err := a.gr.CheckColorAlternatives(lat, lng, producto.IDProducto, color.ID, cantidad)
	if err != nil {
		// Best-effort: la consulta de alternativas jamás puede romper el flujo del pedido.
		log.Printf("[color-alterno] %s: no se pudo consultar alternativas (%v); sigue la espera", from, err)
		return "", false
	}
	if len(alternativas) == 0 {
		return "", false
	}

	// UNA sola alternativa, la primera: es una decisión simple de sí o no, no un menú de
	// colores. Encadenar ofertas ("¿y azul? ¿y amarillo?") marea al cliente.
	alt := alternativas[0]
	log.Printf("[color-alterno] %s: sin conductor para %s; se ofrece %s (%d conductores)",
		from, color.Nombre, alt.Color, alt.Conductores)

	cuerpo := fmt.Sprintf("No tengo cilindros %s disponibles cerca 😔, pero sí %s, que es el "+
		"mismo gas. ¿Te lo envío en %s?", color.Nombre, alt.Color, alt.Color)
	opciones := []string{botonSiAlterno(alt.Color), BotonNoCambioColor}
	if err := a.mandarMenu(from, cuerpo, opciones); err != nil {
		log.Printf("[color-alterno] %s: el menú de cambio falló (%v); sigue la espera", from, err)
		return "", false
	}

	a.store.SetPendingColorSwap(from, conversation.PendingColorSwap{
		ColorOriginal: color.Nombre,
		ColorAlterno:  alt.Color,
		Cantidad:      cantidad,
	})
	t.menuSent = true
	t.lastMenuText = cuerpo + " [" + strings.Join(opciones, " / ") + "]"
	a.store.AppendModel(from, t.lastMenuText)
	return "Se le ofreció al cliente cambiar al color " + alt.Color + " (sí tiene conductor). " +
		"ESPERA su respuesta.", true
}

// Botones del menú de cambio de color. El sí lleva el color (max ~20 chars en WhatsApp).
const BotonNoCambioColor = "No, gracias"

// BotonSeguirEsperando es el "no" de la oferta que sale DURANTE la espera: el cliente no quiere
// cambiar de color y sigue esperando el suyo.
const BotonSeguirEsperando = "No, espero el mío"

// chequeoColorAlterno es cada cuanto se vuelve a preguntar por colores equivalentes mientras el
// cliente espera. La busqueda se consulta cada 7 s; las alternativas no hace falta mirarlas tan
// seguido.
const chequeoColorAlterno = 30 * time.Second

// revisarColorAlternoEnEspera: el cliente espera repartidor para su color y, MIENTRAS, puede
// conectarse un conductor con un color equivalente. Antes eso no se miraba nunca: la oferta de
// cambio solo se hacia al registrar el pedido. Jaime (11/10) pidio amarillo a las 09:31 sin nadie
// cerca; a las 09:32 se conecto Juan Fajardo a 1,4 km con blanco (equivalente) y el bot siguio
// esperando un amarillo que no llegaba. Se ofrece UNA vez por espera, de un solo color, y nunca
// encima de otro menu que el cliente no haya contestado.
func (a *Agent) revisarColorAlternoEnEspera(from, jwt string, lat, lng float64, ahora time.Time) {
	w, ok := a.store.GetPendingWait(from)
	if !ok || w.ColorAlternoOfrecido || len(w.Items) > 1 || w.IDProducto == 0 || w.IDColor == 0 {
		return
	}
	if w.EsperandoRespuesta {
		return // tiene sin contestar el menu de esperar: no se le encima otro
	}
	if _, hay := a.store.GetPendingColorSwap(from); hay {
		return
	}
	if w.ChequeoColorAt > 0 && ahora.Sub(time.Unix(w.ChequeoColorAt, 0)) < chequeoColorAlterno {
		return
	}
	a.ofrecerColorEquivalenteEnEspera(from, jwt, lat, lng, ahora, 0)
}

// ofrecerColorAlVencerLaBusqueda (09/12): venció la búsqueda inicial sin nadie (SIN_CONDUCTOR) y,
// ANTES de preguntarle si quiere esperar, se mira si hay un repartidor con un color equivalente.
// Antes en ese momento solo se ofrecía el color del camión de respaldo, y la revisión de la espera
// se callaba porque el cliente tenía el menú de esperar sin contestar: Alonso (búsqueda 1065) pidió
// amarillo, tenía un blanco a 6 min y solo le llegó "¿deseas esperar?"; una persona del equipo
// tuvo que escribirle a mano para ofrecerle el blanco. Devuelve true si la oferta está en pie
// (salió ahora o ya estaba sin contestar): entonces no se le manda encima el menú de esperar.
func (a *Agent) ofrecerColorAlVencerLaBusqueda(from, jwt string, idBusqueda int, lat, lng float64) bool {
	if sw, hay := a.store.GetPendingColorSwap(from); hay {
		if sw.Respaldo || sw.IDPedido > 0 {
			return false
		}
		// Se le ofreció mientras buscaba y no contestó: ahora la búsqueda espera su decisión, así
		// que su "no, espero el mío" tiene que aceptar la espera. No se le encima el menú de esperar.
		if !sw.SinConductor {
			sw.SinConductor = true
			a.store.SetPendingColorSwap(from, sw)
		}
		return true
	}
	w, ok := a.store.GetPendingWait(from)
	if !ok || w.ColorAlternoOfrecido || w.EsperandoRespuesta || len(w.Items) > 1 || w.IDProducto == 0 || w.IDColor == 0 {
		return false
	}
	return a.ofrecerColorEquivalenteEnEspera(from, jwt, lat, lng, time.Now(), idBusqueda)
}

// ofrecerColorEquivalenteEnEspera pregunta al backend (con el jwt del cliente) y, si hay un color
// equivalente, se lo ofrece. idBusquedaSinConductor > 0: la búsqueda está esperando que el cliente
// diga si espera, así que su "no, espero el mío" tiene que aceptar la espera en el backend.
func (a *Agent) ofrecerColorEquivalenteEnEspera(from, jwt string, lat, lng float64, ahora time.Time, idBusquedaSinConductor int) bool {
	w, ok := a.store.GetPendingWait(from)
	if !ok {
		return false
	}
	if c, hay := cambioDeColorVigente(a.store, from); hay && c.Final {
		// Ya cambió y volvió (o no se le ofrece más): sin rebote (cambio_color.go).
		w.ColorAlternoOfrecido = true
		a.store.SetPendingWait(from, w)
		return false
	}
	w.ChequeoColorAt = ahora.Unix()
	a.store.SetPendingWait(from, w)

	res, err := a.gr.AlternativasDeColor(jwt, lat, lng, w.IDProducto, w.IDColor, w.Cantidad)
	if err != nil {
		log.Printf("[color-alterno] %s: no se pudieron consultar alternativas durante la espera (%v)", from, err)
		return false
	}
	original := w.ColorNombre
	if original == "" {
		original = "que pediste"
	}
	var alt georoutes.AlternativaColor
	var cuerpo string
	switch {
	case len(res.Lista) > 0:
		alt = res.Lista[0]
		cuerpo = fmt.Sprintf("Sigo buscando tu cilindro %s 🔎. Ahora sí tengo %s cerca: es el mismo gas "+
			"y el mismo precio, solo cambia el color del tanque. ¿Te lo envío en %s?", original, alt.Color, alt.Color)
	case res.MasRapido != nil && res.MasRapido.IDColor > 0:
		alt = *res.MasRapido
		cuerpo = TextoColorMasRapido(original, alt)
	default:
		return false
	}
	switch queHacerConLaOferta(a.store, from, alt.Color) {
	case "volver":
		return a.volverAlColorOriginal(from, w, alt.Color)
	case "nada":
		log.Printf("[color-alterno] %s ya cambió de color una vez; no se le ofrece %s (sin rebote)", from, alt.Color)
		w.ColorAlternoOfrecido = true
		a.store.SetPendingWait(from, w)
		return false
	}
	opciones := []string{botonSiAlterno(alt.Color), BotonSeguirEsperando}
	if err := a.mandarMenu(from, cuerpo, opciones); err != nil {
		log.Printf("[color-alterno] %s: la oferta durante la espera no salió (%v)", from, err)
		return false // no se marca: en el proximo chequeo se vuelve a intentar
	}
	a.store.SetPendingColorSwap(from, conversation.PendingColorSwap{
		ColorOriginal:  w.ColorNombre,
		ColorAlterno:   alt.Color,
		Cantidad:       w.Cantidad,
		DuranteEspera:  true,
		SinConductor:   idBusquedaSinConductor > 0,
		IDColorAlterno: alt.IDColor,
		IDBusqueda:     w.IDBusqueda,
	})
	if actual, sigue := a.store.GetPendingWait(from); sigue {
		actual.ColorAlternoOfrecido = true
		a.store.SetPendingWait(from, actual)
	}
	texto := cuerpo + " [" + strings.Join(opciones, " / ") + "]"
	a.store.LogMessage(from, "system", texto)
	a.store.AppendModel(from, texto)
	log.Printf("[color-alterno] %s: durante la espera (busqueda %d) se ofrece %s (%d conductores, sin conductor=%v)",
		from, w.IDBusqueda, alt.Color, alt.Conductores, idBusquedaSinConductor > 0)
	return true
}

// volverAlColorOriginal: ya había cambiado de color y apareció un repartidor con el que pidió AL PRINCIPIO. Se
// vuelve a ese sin preguntarle (es lo que quería) y ya no se le ofrece nada más (cambio_color.go). Mismo camino que
// su "sí": se cierra la búsqueda de ahora y se registra con el color original.
func (a *Agent) volverAlColorOriginal(from string, w conversation.PendingWait, original string) bool {
	log.Printf("[color-alterno] %s: hay %s, el color que pidió al principio; se vuelve sin preguntar (busqueda %d)",
		from, original, w.IDBusqueda)
	anotarCambioDeColor(a.store, from, w.ColorNombre, original)
	cerrarCambioDeColor(a.store, from)
	a.cerrarEsperaYBusqueda(from, "vuelve a su color "+original)
	t := &turno{}
	a.runTool(t, from, "registrar_pedido", map[string]any{"color": original, "cantidad": w.Cantidad})
	aviso := fmt.Sprintf("¡Buenas noticias! 🙌 Encontré un repartidor con tu cilindro %s, el que pediste al "+
		"principio, así que te lo cambio a %s.", strings.ToUpper(original), strings.ToUpper(original))
	if !t.menuSent {
		aviso += "\n\n" + a.mensajeDelPedido(t, from)
	}
	if a.enviarTexto != nil {
		_ = a.enviarTexto(from, aviso)
	} else if err := whatsapp.SendText(a.cfg, from, aviso); err != nil {
		log.Printf("[color-alterno] %s: el aviso de la vuelta a %s no salió (%v)", from, original, err)
	}
	a.store.LogMessage(from, "system", aviso)
	a.store.AppendModel(from, aviso)
	return true
}

// TextoColorMasRapido: hay repartidores de su color pero ninguno lo tomó, y uno con un color
// equivalente se lo puede llevar. Natural y corto, sin prometerle el tiempo de alguien que no
// contesta.
func TextoColorMasRapido(original string, alt georoutes.AlternativaColor) string {
	llega := "cerca"
	if alt.Minutos != nil && *alt.Minutos > 0 {
		llega = fmt.Sprintf("que llega en unos %d min", *alt.Minutos)
	}
	return fmt.Sprintf("Todavía ningún repartidor con cilindro %s tomó tu pedido 😕. Tengo uno con %s %s: "+
		"es el mismo gas y el mismo precio, solo cambia el color del tanque. ¿Te lo envío en %s?",
		strings.ToUpper(original), strings.ToUpper(alt.Color), llega, strings.ToLower(alt.Color))
}

func botonSiAlterno(color string) string {
	b := "Sí, " + strings.ToLower(color)
	if len(b) > 20 {
		b = b[:20]
	}
	return b
}

// ResponderCambioColor resuelve la respuesta al menú de cambio de color, en código (mismo
// patrón que el resto de menus.go): "sí" registra el pedido con el color alterno EN ESTE
// TURNO; "no" lo deja como no-asignado para gestión manual y se despide con cordialidad.
// Cualquier otra cosa va al modelo.
func (a *Agent) ResponderCambioColor(from, texto string) (string, bool) {
	sw, hay := a.store.GetPendingColorSwap(from)
	if !hay {
		return "", false
	}
	if sw.IDPedido > 0 {
		// La oferta de un pedido que ya existe (colorpedido.go): su "sí" cambia ESE pedido, no
		// registra otro. Normalmente ya la resolvió ResponderColorDelPedido, que va antes.
		return a.responderColorDelPedido(from, texto, sw)
	}
	respuesta := normalizarRespuesta(texto)
	if sw.Respaldo {
		return a.responderColorDelRespaldo(from, respuesta, sw)
	}

	switch {
	case respuesta == normalizarRespuesta(botonSiAlterno(sw.ColorAlterno)) || respuestasAfirmativas[respuesta]:
		a.store.ClearPendingColorSwap(from)
		anotarCambioDeColor(a.store, from, sw.ColorOriginal, sw.ColorAlterno)
		log.Printf("[color-alterno] %s aceptó el cambio a %s; se registra en código", from, sw.ColorAlterno)
		if sw.DuranteEspera {
			// Se cierra la busqueda del color original ANTES de registrar: si no, quedarian dos
			// pedidos buscando conductor (el original y el del color nuevo).
			a.cerrarEsperaYBusqueda(from, "acepto el color "+sw.ColorAlterno)
		}
		// Por runTool, como todos los interceptores: es quien crea el ticket si falla.
		t := &turno{}
		a.runTool(t, from, "registrar_pedido", map[string]any{
			"color": sw.ColorAlterno, "cantidad": sw.Cantidad,
		})
		if t.menuSent {
			return "", true // registrarPedido mandó otro menú (p. ej. confirmar dirección)
		}
		return a.mensajeDelPedido(t, from), true

	case sw.DuranteEspera && (respuesta == normalizarRespuesta(BotonSeguirEsperando) ||
		respuesta == normalizarRespuesta(BotonNoCambioColor) || respuestasNegativas[respuesta]):
		// Durante la espera, "no" es "sigo esperando el mio": la busqueda sigue abierta.
		a.store.ClearPendingColorSwap(from)
		if sw.SinConductor {
			// La búsqueda venció y está esperando que el cliente diga si espera: "espero el mío"
			// es SÍ esperar (si no, se cerraría sola al no contestar).
			a.seguirEsperandoElSuyo(from, sw)
		}
		log.Printf("[color-alterno] %s no quiso el cambio a %s; sigue esperando su %s", from,
			sw.ColorAlterno, sw.ColorOriginal)
		darSegundaOportunidad(a.store, from, sw)
		return fmt.Sprintf("Perfecto 👍 Sigo buscando un repartidor con tu cilindro %s y te aviso "+
			"apenas lo tenga.", strings.ToLower(sw.ColorOriginal)) + textoSegundaOportunidad(sw.ColorAlterno), true

	case respuesta == normalizarRespuesta(BotonNoCambioColor) || respuestasNegativas[respuesta]:
		a.store.ClearPendingColorSwap(from)
		log.Printf("[color-alterno] %s no quiso el cambio a %s; queda en gestión manual", from, sw.ColorAlterno)
		// El pedido original (color sin conductor) queda registrado para gestión manual,
		// igual que cuando el cliente no quiere esperar.
		if w, ok := a.store.GetPendingWait(from); ok {
			a.avisarSinRepartidor(from, w, "Sin conductor con su color; NO aceptó el equivalente "+
				sw.ColorAlterno+". Quedó en No asignados.")
		}
		a.registrarNoAsignado(from)
		// Cierra tambien la busqueda del backend: si no, seguiria buscando repartidor para un
		// color que el cliente ya rechazo. Ver cerrarEsperaYBusqueda.
		a.cerrarEsperaYBusqueda(from, "rechazo el color alterno")
		a.store.ClearPedidoEnCurso(from)
		return fmt.Sprintf("Entendido 🙏 ¡Gracias por escribirnos! Cuando necesites tu gas %s "+
			"o cualquier otro, aquí estoy 😊", strings.ToLower(sw.ColorOriginal)), true
	}

	// Una pregunta, un matiz ("¿y cuánto cuesta el azul?"): la atiende el modelo.
	return "", false
}

// ofrecerColorDelRespaldo: nadie tomó el pedido y el repartidor de RESPALDO (el camión de Ubi)
// no lleva el color pedido pero sí uno equivalente. Dueño, 12/10: "antes de asignar a William
// debe preguntar que hay un blanco, si desea realizar el cambio". Se ofrece UNA vez por espera y
// ANTES de "¿deseas esperar?". Devuelve true si la oferta está en pie (salió ahora o ya estaba sin
// contestar): entonces no se le manda encima el menú de esperar.
func (a *Agent) ofrecerColorDelRespaldo(from string, idBusqueda int, alt *georoutes.AlternativaRespaldo) bool {
	if alt == nil || alt.IDColor == 0 {
		return false
	}
	if sw, hay := a.store.GetPendingColorSwap(from); hay {
		return sw.Respaldo // ya se le preguntó y no contesta: no se le encima el menú de esperar
	}
	w, ok := a.store.GetPendingWait(from)
	if !ok || w.RespaldoOfrecido {
		return false
	}
	cuerpo := TextoColorDelRespaldo(w.ColorNombre, alt)
	opciones := []string{botonSiAlterno(alt.Color), BotonSeguirEsperando}
	if err := a.mandarMenu(from, cuerpo, opciones); err != nil {
		log.Printf("[respaldo-color] %s: la oferta no salió (%v); va el menú de esperar", from, err)
		return false
	}
	a.store.SetPendingColorSwap(from, conversation.PendingColorSwap{
		ColorOriginal: w.ColorNombre, ColorAlterno: alt.Color, Cantidad: w.Cantidad,
		DuranteEspera: true, Respaldo: true, IDColorAlterno: alt.IDColor, IDBusqueda: idBusqueda,
	})
	w.RespaldoOfrecido = true
	a.store.SetPendingWait(from, w)
	texto := cuerpo + " [" + strings.Join(opciones, " / ") + "]"
	a.store.LogMessage(from, "system", texto)
	a.store.AppendModel(from, texto)
	log.Printf("[respaldo-color] %s: sin repartidor para %s; el camión ofrece %s (busqueda %d)",
		from, w.ColorNombre, alt.Color, idBusqueda)
	return true
}

// TextoColorDelRespaldo: corto, con el color que pidió, el que le llevamos y cuándo llega.
func TextoColorDelRespaldo(original string, alt *georoutes.AlternativaRespaldo) string {
	if original == "" {
		original = "que pediste"
	}
	llega := ""
	if alt.Minutos > 0 {
		llega = fmt.Sprintf(" y llega en unos %d min", alt.Minutos)
	}
	return fmt.Sprintf("No encontramos repartidor con tu cilindro %s cerca 😕. Nuestro camión Ubi te "+
		"lo lleva en %s (es el mismo gas)%s. ¿Te sirve?", strings.ToUpper(original), strings.ToUpper(alt.Color), llega)
}

// responderColorDelRespaldo resuelve el sí / no de la oferta del camión de respaldo.
func (a *Agent) responderColorDelRespaldo(from, respuesta string, sw conversation.PendingColorSwap) (string, bool) {
	switch {
	case respuesta == normalizarRespuesta(botonSiAlterno(sw.ColorAlterno)) || respuestasAfirmativas[respuesta]:
		a.store.ClearPendingColorSwap(from)
		if err := a.aceptarColorDelRespaldo(from, sw); err != nil {
			log.Printf("[respaldo-color] %s: no se pudo asignar al camión (%v); sigue esperando su %s",
				from, err, sw.ColorOriginal)
			a.seguirEsperandoElSuyo(from, sw)
			return fmt.Sprintf("Uy, nuestro camión ya no puede llevarlo 😕. Sigo buscando tu cilindro %s "+
				"y te aviso apenas lo tenga.", strings.ToLower(sw.ColorOriginal)), true
		}
		anotarCambioDeColor(a.store, from, sw.ColorOriginal, sw.ColorAlterno)
		log.Printf("[respaldo-color] %s aceptó %s; se lo lleva el camión", from, sw.ColorAlterno)
		// El aviso con el repartidor, la placa y el seguimiento lo manda la búsqueda al verla ASIGNADA.
		return fmt.Sprintf("¡Listo! 🚚 Te lo llevamos en %s con nuestro camión. En un momento te paso "+
			"los datos del repartidor.", strings.ToLower(sw.ColorAlterno)), true

	case respuesta == normalizarRespuesta(BotonSeguirEsperando) ||
		respuesta == normalizarRespuesta(BotonNoCambioColor) || respuestasNegativas[respuesta]:
		a.store.ClearPendingColorSwap(from)
		a.seguirEsperandoElSuyo(from, sw)
		log.Printf("[respaldo-color] %s no quiso %s; sigue esperando su %s", from, sw.ColorAlterno, sw.ColorOriginal)
		return fmt.Sprintf("Perfecto 👍 Sigo buscando un repartidor con tu cilindro %s y te aviso apenas "+
			"lo tenga.", strings.ToLower(sw.ColorOriginal)), true
	}
	return "", false
}

// aceptarColorDelRespaldo le pide al backend el cambio de color y la asignación al camión, y deja
// la espera con el color nuevo para que el aviso de "ya tienes repartidor" lo diga bien.
func (a *Agent) aceptarColorDelRespaldo(from string, sw conversation.PendingColorSwap) error {
	account, ok := a.store.GetAccount(from)
	if !ok {
		return fmt.Errorf("sin cuenta")
	}
	tokens, err := a.gr.Login(account.Username, account.Password)
	if err != nil {
		return err
	}
	res, err := a.gr.RespaldoCambioColor(tokens.Access, sw.IDBusqueda, sw.IDColorAlterno)
	if err != nil {
		return err
	}
	if res == nil || res.Estado != georoutes.BusquedaAsignado {
		return fmt.Errorf("la búsqueda quedó en %v", res)
	}
	if w, ok := a.store.GetPendingWait(from); ok {
		w.IDColor, w.ColorNombre = sw.IDColorAlterno, sw.ColorAlterno
		a.store.SetPendingWait(from, w)
	}
	return nil
}

// seguirEsperandoElSuyo: dijo que no al color del camión (o falló). La búsqueda está en
// SIN_CONDUCTOR esperando una decisión: se acepta la espera, que es lo que el cliente quiere, y
// cuenta como la primera ronda (para que no le llegue enseguida el "¿deseas esperar?").
func (a *Agent) seguirEsperandoElSuyo(from string, sw conversation.PendingColorSwap) {
	if w, ok := a.store.GetPendingWait(from); ok {
		w.EsperandoRespuesta = false
		if w.RondaEspera == 0 {
			w.RondaEspera = 1
		}
		w.UltimaRondaAt = time.Now().Unix()
		a.store.SetPendingWait(from, w)
	}
	a.decidirEsperaBackend(from, sw.IDBusqueda, true)
}

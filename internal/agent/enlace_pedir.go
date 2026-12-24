package agent

// EL ENLACE PARA PEDIR, CON UN BOTÓN (24/12).
//
// Dueño: "la idea era que se abra directamente en el WhatsApp, o por último que se cree un botón, no un link https
// larguísimo". La página de pedido web (backend, pedido_web.py) vale un rato; cuando vence muestra "Pedir mi enlace
// por WhatsApp", que abre este chat con TextoPedirEnlace ya escrito. Aquí se le contesta con un botón que abre el
// enlace nuevo (/p/...), sin el link a la vista.

import (
	"log"
	"strings"

	"wp-llm-gas/internal/whatsapp"
)

// TextoPedirEnlace es el mensaje que deja escrito el botón de la página (pedido_web.TEXTO_PEDIR_ENLACE).
const TextoPedirEnlace = "Quiero mi enlace para pedir gas"

// BotonPedir es el texto del botón (Meta lo corta a 20 caracteres).
const BotonPedir = "🛒 Pedir gas aquí"

const cuerpoEnlace = "¡Claro! 😊 Toca el botón para pedir tu gas: eliges dónde, el color y la cantidad, y te mostramos " +
	"cuándo llega."

// esPedirEnlace: el mensaje del botón de la página, con o sin tildes, signos o mayúsculas.
func esPedirEnlace(texto string) bool {
	return strings.Contains(normalizar(texto), normalizar(TextoPedirEnlace))
}

// ResponderPedirEnlace contesta TextoPedirEnlace con el botón al enlace nuevo. False si no era eso o si no se pudo
// (sin cuenta del cliente o sin enlace): entonces sigue al modelo, como cualquier mensaje.
func (a *Agent) ResponderPedirEnlace(from, texto string) bool {
	if !esPedirEnlace(texto) {
		return false
	}
	account, hay := a.store.GetAccount(from)
	if !hay || account.JWT == "" {
		return false
	}
	url, err := a.gr.EnlacePedidoWeb(account.JWT)
	if err != nil || url == "" {
		log.Printf("[enlace-pedir] %s: el backend no dio el enlace: %v", from, err)
		return false
	}
	a.store.LogMessage(from, "model", cuerpoEnlace+"\n["+BotonPedir+": "+url+"]")
	if a.enviarBoton != nil {
		return a.enviarBoton(from, cuerpoEnlace, BotonPedir, url) == nil
	}
	if err := whatsapp.SendBotonEnlace(a.cfg, from, cuerpoEnlace, BotonPedir, url); err != nil {
		log.Printf("[enlace-pedir] %s: no salió el botón: %v", from, err)
		return false
	}
	return true
}

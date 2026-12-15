// Cliente que ACABA de recibir su gas: no se le vende otro (15/12).
//
// Ana María recibió su pedido #1507 a las 14:10 y lo calificó con 5 a las 14:22. A su "Muchas
// gracias, son eficientes" el bot contestó "¿Te gustaría hacer un pedido? Te envío lo mismo de la
// última vez", porque el prompt le dice al modelo que ofrezca repetir el último pedido. Ella contestó
// "El próximo pedido será amarillo, porque tengo 1 cilindro blanco y otro amarillo" (información para
// la próxima vez), el modelo lo tomó como pedido, preguntó cuántos, ella dijo "1" y se abrió la
// búsqueda 1243, ofrecida a dos repartidores. Hizo falta "No, ahora no" y dos "Cancelar".
//
// La marca vive en memoria: si el bot se reinicia, solo se pierde esta cortesía.
package agent

import (
	"regexp"
	"strings"
	"sync"
	"time"
)

// VentanaRecienEntregado es cuánto tiempo después de una entrega no se le ofrece otro pedido.
const VentanaRecienEntregado = 12 * time.Hour

var entregados sync.Map // teléfono -> time.Time de la entrega

// MarcarEntregado anota que al cliente se le acaba de entregar un pedido (aviso del backend).
func MarcarEntregado(phone string) {
	entregados.Store(phone, time.Now())
}

// recienEntregado dice hace cuánto se le entregó un pedido, si fue dentro de la ventana.
func recienEntregado(phone string) (time.Duration, bool) {
	v, ok := entregados.Load(phone)
	if !ok {
		return 0, false
	}
	hace := time.Since(v.(time.Time))
	if hace > VentanaRecienEntregado {
		entregados.Delete(phone)
		return 0, false
	}
	return hace, true
}

// Lo que alguien dice del PRÓXIMO pedido no es un pedido para ahora.
var (
	proximoPedidoRe = regexp.MustCompile(`\b(proximo pedido|siguiente pedido|la proxima vez|para la proxima|` +
		`el proximo sera|la proxima sera|cuando se me acabe|despues le pido|despues te pido|luego le pido|` +
		`luego te pido)\b`)
	// Lo que sí lo vuelve un pedido para ya.
	pideParaYaRe = regexp.MustCompile(`\b(ahora|ahorita|hoy|ya mismo|urgente|mandame|mandeme|enviame|enviemelo|` +
		`envieme|traeme|traigame|necesito|quiero pedir|quisiera pedir)\b`)
	colorProximoRe = regexp.MustCompile(`\b(?:proximo pedido|siguiente pedido|el proximo|la proxima)\b.*?\b` +
		`(amarillo|blanco|azul|verde|rojo|naranja|gris|celeste|morado|rosado)\b`)
)

// hablaDelProximoPedido dice si el mensaje habla del pedido de OTRA vez y no pide nada ahora.
// Devuelve el color si lo nombró ("el próximo pedido será amarillo" -> "AMARILLO").
func hablaDelProximoPedido(texto string) (string, bool) {
	t := sinEmojis(normalizarRespuesta(texto))
	if strings.ContainsAny(texto, "?¿") || !proximoPedidoRe.MatchString(t) || pideParaYaRe.MatchString(t) {
		return "", false
	}
	if m := colorProximoRe.FindStringSubmatch(t); m != nil {
		return strings.ToUpper(m[1]), true
	}
	return "", true
}

// ResponderProximoPedido contesta en código "el próximo pedido será amarillo": se anota (queda en el
// historial para el modelo) y no se abre ningún pedido. Solo sin nada en curso: con una búsqueda, un
// pedido vivo o uno a medio armar, el mensaje sigue su camino normal.
func (a *Agent) ResponderProximoPedido(from, texto string) (string, bool) {
	color, ok := hablaDelProximoPedido(texto)
	if !ok {
		return "", false
	}
	if _, hay := a.store.GetPendingWait(from); hay {
		return "", false
	}
	if _, hay := a.store.GetActivePedido(from); hay {
		return "", false
	}
	if p, hay := a.store.GetPedidoEnCurso(from); hay && !p.Vacio() {
		return "", false
	}
	saludo := "¡Anotado"
	if nombre := primerNombre(a.nombreDe(from)); nombre != "" {
		saludo += ", " + nombre
	}
	msg := saludo + "! 🙌 "
	if color != "" {
		msg += "Para tu próximo pedido te mando " + strings.ToLower(color) + ". "
	}
	msg += "Cuando lo necesites, solo escríbeme y te lo envío 😊"
	a.store.AppendUser(from, texto)
	a.store.AppendModel(from, msg+" [nota interna: el cliente NO pidió nada ahora; habló de su próximo pedido]")
	return msg, true
}

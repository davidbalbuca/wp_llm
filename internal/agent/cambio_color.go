package agent

// SIN REBOTE ENTRE COLORES (31/12).
//
// Del 10 al 31/12 nueve clientes recibieron de 2 a 5 ofertas de color seguidas. …4439 (27/12) dijo "Sí, blanco",
// "Sí, amarillo" y "Sí, blanco" en cuatro minutos y terminó cancelando; …5989 (20/12) recibió cinco. Cada "sí"
// cierra la búsqueda y registra un pedido nuevo con el otro color; la espera de ese pedido nace con "todavía no se
// le ofreció otro color", y si ningún repartidor lo toma, se le ofrece... su color de antes. Dueño: "si un
// repartidor tiene el color que el cliente pidió al principio, se le asigna directo, sin preguntarle".
//
// La regla:
//   - El primer cambio se pregunta, como siempre.
//   - Si ya cambió una vez y aparece un repartidor con el color que pidió AL PRINCIPIO, se vuelve a ese sin
//     preguntarle (es lo que quería) y ya no se le ofrece nada más.
//   - Cualquier otro cambio después del primero, no se le ofrece.
//
// Y una SEGUNDA OPORTUNIDAD (lo que hizo una persona del equipo con …4231, 29/12: "el gas es el mismo, solo que el
// tanque de otro color; si me dices blanco te entrego un blanco ahora"): al que dice "no, espero el mío" se le
// explica eso en la misma respuesta, y si en los próximos minutos escribe el color ofrecido, se hace el cambio.
//
// En memoria: si el bot se reinicia, lo peor que pasa es que se le vuelva a preguntar como antes.

import (
	"strings"
	"sync"
	"time"

	"wp-llm-gas/internal/conversation"
)

// vigenciaCambioColor: lo que dura el recuerdo del cambio. Cubre de sobra la búsqueda y la espera de un pedido.
const vigenciaCambioColor = 90 * time.Minute

// vigenciaSegundaOportunidad: cuánto tiempo después del "no" vale escribir el color ofrecido. El backend guarda la
// propuesta del pedido 10 min (color_alterno.PROPUESTA_SEGUNDOS).
const vigenciaSegundaOportunidad = 10 * time.Minute

type cambioDeColor struct {
	Original string    // el color que pidió al principio
	Nuevo    string    // al que cambió
	Final    bool      // ya volvió a su color de antes (o no se le ofrece más): nada más
	At       time.Time // cuándo
}

var cambiosDeColor sync.Map // teléfono → cambioDeColor

type segundaOportunidad struct {
	Oferta conversation.PendingColorSwap
	Hasta  time.Time
}

var segundasOportunidades sync.Map // teléfono → segundaOportunidad

// claveCambio: por teléfono Y por almacén de conversaciones. En producción hay uno solo; en los tests, cada uno tiene
// el suyo y así no se mezclan los recuerdos de una prueba con los de otra. Se guarda el almacén mismo (no su
// dirección): mientras haya un recuerdo, ese almacén no se libera y su dirección no la hereda otro.
type claveCambio struct {
	st   conversation.Store
	from string
}

func clave(st conversation.Store, from string) claveCambio { return claveCambio{st: st, from: from} }

func mismoColor(a, b string) bool {
	return a != "" && strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// anotarCambioDeColor: el cliente aceptó cambiar de `de` a `a`. Si ya había cambiado antes, el original sigue siendo
// el primero, y vuelve a él queda como final.
func anotarCambioDeColor(st conversation.Store, from, de, a string) {
	segundasOportunidades.Delete(clave(st, from))
	if c, hay := cambioDeColorVigente(st, from); hay {
		c.Nuevo, c.At = a, time.Now()
		c.Final = c.Final || mismoColor(a, c.Original)
		cambiosDeColor.Store(clave(st, from), c)
		return
	}
	cambiosDeColor.Store(clave(st, from), cambioDeColor{Original: de, Nuevo: a, At: time.Now()})
}

func cerrarCambioDeColor(st conversation.Store, from string) {
	if c, hay := cambioDeColorVigente(st, from); hay {
		c.Final = true
		cambiosDeColor.Store(clave(st, from), c)
	}
}

func cambioDeColorVigente(st conversation.Store, from string) (cambioDeColor, bool) {
	v, hay := cambiosDeColor.Load(clave(st, from))
	if !hay {
		return cambioDeColor{}, false
	}
	c := v.(cambioDeColor)
	if time.Since(c.At) > vigenciaCambioColor {
		cambiosDeColor.Delete(clave(st, from))
		return cambioDeColor{}, false
	}
	return c, true
}

// OlvidarCambioDeColor: el pedido terminó (entregado o cancelado). El próximo pedido empieza de cero.
func OlvidarCambioDeColor(st conversation.Store, from string) {
	cambiosDeColor.Delete(clave(st, from))
	segundasOportunidades.Delete(clave(st, from))
}

// queHacerConLaOferta decide sobre una oferta de color `alterno`: "preguntar" (la primera vez), "volver" (ya cambió
// una vez y este es el color que pidió al principio: se hace sin preguntar) o "nada".
func queHacerConLaOferta(st conversation.Store, from, alterno string) string {
	c, hay := cambioDeColorVigente(st, from)
	switch {
	case !hay:
		return "preguntar"
	case !c.Final && mismoColor(alterno, c.Original):
		return "volver"
	default:
		return "nada"
	}
}

// darSegundaOportunidad: dijo que no a `sw`; si en los próximos minutos escribe ese color, se hace el cambio.
func darSegundaOportunidad(st conversation.Store, from string, sw conversation.PendingColorSwap) {
	sw.OfrecidoAt = time.Now().Unix()
	segundasOportunidades.Store(clave(st, from), segundaOportunidad{Oferta: sw, Hasta: time.Now().Add(vigenciaSegundaOportunidad)})
}

// tomarSegundaOportunidad: si `texto` pide el color que se le ofreció hace poco (y dijo que no), devuelve esa oferta
// y la consume.
func tomarSegundaOportunidad(st conversation.Store, from, texto string) (conversation.PendingColorSwap, bool) {
	v, hay := segundasOportunidades.Load(clave(st, from))
	if !hay {
		return conversation.PendingColorSwap{}, false
	}
	so := v.(segundaOportunidad)
	if time.Now().After(so.Hasta) {
		segundasOportunidades.Delete(clave(st, from))
		return conversation.PendingColorSwap{}, false
	}
	if !pideElColor(texto, so.Oferta.ColorAlterno) {
		return conversation.PendingColorSwap{}, false
	}
	segundasOportunidades.Delete(clave(st, from))
	return so.Oferta, true
}

// pideElColor: "blanco", "Sí, blanco", "ok el blanco", "blanco por favor"... sí; "no quiero blanco" no. Corto a
// propósito: una frase larga ("¿y el blanco cuánto cuesta?") la atiende el modelo.
func pideElColor(texto, color string) bool {
	if strings.ContainsAny(texto, "?¿") {
		return false // una pregunta: la atiende el modelo
	}
	t := normalizarRespuesta(texto)
	c := normalizarRespuesta(color)
	if c == "" || !strings.Contains(t, c) || len(strings.Fields(t)) > 5 {
		return false
	}
	for _, w := range strings.Fields(t) {
		switch w {
		case "no", "nunca", "tampoco", "cuanto", "cuesta", "precio", "igual", "diferencia", "porque", "como":
			return false
		}
	}
	return true
}

// textoSegundaOportunidad: lo que se le agrega al "sigo buscando el tuyo".
func textoSegundaOportunidad(alterno string) string {
	return " Si cambias de idea, escríbeme *" + strings.ToUpper(alterno) + "* y te lo envío: es el mismo gas y el " +
		"mismo precio, solo cambia el color del tanque."
}

// DOS DIRECCIONES CON EL MISMO NOMBRE ("Casa" y "Casa").
//
// William Azas, 14/12: tenía guardadas dos "Casa", una en Hermano Miguel y otra en el centro (el pin por defecto del
// mapa, "Dirección no disponible"). Mandó su ubicación de Hermano Miguel, el bot la reconoció como "Casa" y le mandó
// ese NOMBRE al backend, que tomó la primera "Casa": los pedidos #1482 y #1484 fueron los dos al centro y la
// repartidora llegó dos veces a donde no era. Dueño: "lo ideal sería que le corrija y le diga que tiene dos
// direcciones de casa; debe ser inteligente y decirle a cuál de las dos le envía; tiene que tener mayor autonomía".
//
// Así que el bot, solo:
//   - si el cliente MANDA su ubicación y coincide con una de ellas, el gas va ahí, le dice a cuál y borra la otra
//     (el backend solo la desactiva) para que no se vuelva a confundir;
//   - si el cliente solo NOMBRA "Casa" (sin ubicación), le pregunta a cuál de las dos, mostrándole la calle de cada
//     una; al elegir, se borra la otra;
//   - si guarda una ubicación con un nombre que ya tenía en otro sitio, reemplaza la vieja en vez de duplicarla.
//
// El backend, por su lado, ya no toma la primera por nombre: usa la que está donde el cliente mandó la ubicación.
package agent

import (
	"fmt"
	"log"
	"strings"
	"time"

	"wp-llm-gas/internal/georoutes"
)

// eleccionDeCasa es la pregunta "¿a cuál de tus dos Casa?" mientras el cliente contesta.
type eleccionDeCasa struct {
	opciones []georoutes.SavedDirection
	cuando   time.Time
}

// vigenciaEleccionDeCasa: pasado este rato, la respuesta ya no se lee como elección (el cliente siguió con otra cosa).
const vigenciaEleccionDeCasa = 30 * time.Minute

// homonimas devuelve las direcciones con nombre del cliente que se llaman `alias` (sin la interna 'WhatsApp').
func homonimas(dirs []georoutes.SavedDirection, alias string) []georoutes.SavedDirection {
	nombre := normalizar(alias)
	var salida []georoutes.SavedDirection
	for _, d := range dirs {
		if nombre == "" || strings.EqualFold(d.Alias, aliasInternoWhatsApp) || normalizar(d.Alias) != nombre {
			continue
		}
		salida = append(salida, d)
	}
	return salida
}

// enSitiosDistintos dice si entre esas direcciones hay al menos dos que NO son el mismo lugar. Dos "Casa" a 20 m
// son la misma casa guardada dos veces: no confunden a nadie.
func enSitiosDistintos(dirs []georoutes.SavedDirection) bool {
	for i := range dirs {
		for j := i + 1; j < len(dirs); j++ {
			if !mismaUbicacion(dirs[i].Latitude, dirs[i].Longitude, dirs[j].Latitude, dirs[j].Longitude) {
				return true
			}
		}
	}
	return false
}

// calleParaElCliente es cómo se le nombra una dirección guardada: su calle, o que no tiene calle.
func calleParaElCliente(d georoutes.SavedDirection) string {
	calle := strings.TrimSpace(d.Direccion)
	if calle == "" || esDireccionDeRespaldo(calle) || strings.EqualFold(calle, "Dirección no disponible") ||
		strings.HasPrefix(calle, "Ubicación de ") {
		return "sin calle registrada"
	}
	return calle
}

// quitarHomonimas borra las OTRAS direcciones que se llaman como `usada` y están en otro sitio, y deja listo el
// aviso para el cliente (se antepone al próximo mensaje que salga, ver conAvisoDeCasas). Devuelve las borradas.
func (a *Agent) quitarHomonimas(from, jwt string, dirs []georoutes.SavedDirection, usada georoutes.SavedDirection) []georoutes.SavedDirection {
	var borradas []georoutes.SavedDirection
	for _, d := range homonimas(dirs, usada.Alias) {
		if d.ID == usada.ID || mismaUbicacion(d.Latitude, d.Longitude, usada.Latitude, usada.Longitude) {
			continue
		}
		if err := a.gr.DeleteDirection(jwt, d.ID); err != nil {
			log.Printf("[casas-repetidas] %s: no se pudo borrar la otra %q (#%d): %v", from, d.Alias, d.ID, err)
			continue
		}
		log.Printf("[casas-repetidas] %s: se borró la otra %q (#%d, %s); el pedido va a la #%d", from, d.Alias, d.ID,
			calleParaElCliente(d), usada.ID)
		borradas = append(borradas, d)
	}
	if len(borradas) > 0 {
		a.avisosDeCasas.Store(from, avisoCasasRepetidas(usada, borradas))
	}
	return borradas
}

func avisoCasasRepetidas(usada georoutes.SavedDirection, borradas []georoutes.SavedDirection) string {
	otras := make([]string, 0, len(borradas))
	for _, d := range borradas {
		otras = append(otras, calleParaElCliente(d))
	}
	cual := "la otra"
	if len(borradas) > 1 {
		cual = "las otras"
	}
	return fmt.Sprintf("📍 Tenías %d direcciones guardadas como *%s*. Tu gas va a la de %s, y %s (%s) la quité "+
		"para que no se vuelva a confundir. Si también la usas, compártemela cuando quieras y la guardo con otro "+
		"nombre 😊", len(borradas)+1, strings.TrimSpace(usada.Alias), calleParaElCliente(usada), cual,
		strings.Join(otras, "; "))
}

// conAvisoDeCasas antepone, UNA vez, el aviso de que se ordenaron sus direcciones repetidas.
func (a *Agent) conAvisoDeCasas(from, mensaje string) string {
	v, hay := a.avisosDeCasas.LoadAndDelete(from)
	if !hay {
		return mensaje
	}
	aviso := v.(string)
	if strings.TrimSpace(mensaje) == "" {
		return aviso
	}
	return aviso + "\n\n" + mensaje
}

// preguntarCualCasa manda el menú "¿a cuál de tus Casa?" con la calle de cada una. true si salió.
func (a *Agent) preguntarCualCasa(from string, opciones []georoutes.SavedDirection) bool {
	if len(opciones) > 9 {
		opciones = opciones[:9]
	}
	alias := strings.TrimSpace(opciones[0].Alias)
	var cuerpo strings.Builder
	fmt.Fprintf(&cuerpo, "Tienes %d direcciones guardadas como *%s* 🏠 ¿A cuál te lo envío?\n", len(opciones), alias)
	botones := make([]string, 0, len(opciones)+1)
	for i, d := range opciones {
		etiqueta := fmt.Sprintf("%s %d", alias, i+1)
		fmt.Fprintf(&cuerpo, "\n*%s*: %s", etiqueta, calleParaElCliente(d))
		botones = append(botones, etiqueta)
	}
	botones = append(botones, BotonOtraUbicacion)
	if err := a.mandarMenu(from, cuerpo.String(), botones); err != nil {
		log.Printf("[casas-repetidas] %s: el menú falló (%v)", from, err)
		return false
	}
	a.eligiendoCasa.Store(from, eleccionDeCasa{opciones: opciones, cuando: a.ahora()})
	a.store.AppendModel(from, cuerpo.String()+" ["+strings.Join(botones, " / ")+"]")
	a.store.LogMessage(from, "bot", cuerpo.String())
	log.Printf("[casas-repetidas] %s tiene %d %q en sitios distintos; se le pregunta a cuál", from, len(opciones), alias)
	return true
}

// casaElegida lee la respuesta al menú de preguntarCualCasa: "Casa 2", "2", "la 2". ok=false si no es una elección
// (una frase cualquiera sigue al modelo, como siempre).
func (a *Agent) casaElegida(from, texto string) (georoutes.SavedDirection, bool) {
	v, hay := a.eligiendoCasa.Load(from)
	if !hay {
		return georoutes.SavedDirection{}, false
	}
	e := v.(eleccionDeCasa)
	if a.ahora().Sub(e.cuando) > vigenciaEleccionDeCasa {
		a.eligiendoCasa.Delete(from)
		return georoutes.SavedDirection{}, false
	}
	limpio := normalizar(texto)
	alias := normalizar(e.opciones[0].Alias)
	for i, d := range e.opciones {
		n := fmt.Sprint(i + 1)
		switch limpio {
		case alias + " " + n, n, "la " + n, "el " + n, "opcion " + n:
			a.eligiendoCasa.Delete(from)
			return d, true
		}
	}
	return georoutes.SavedDirection{}, false
}

// reemplazarHomonimas: el cliente acaba de guardar (lat, lng) como `nombre`; las OTRAS que se llamaban igual en otro
// sitio se borran. Best-effort: si no se pueden leer o borrar, queda como antes.
func (a *Agent) reemplazarHomonimas(from, jwt, nombre string, lat, lng float64) []georoutes.SavedDirection {
	dirs, err := a.gr.GetDirections(jwt)
	if err != nil {
		log.Printf("[casas-repetidas] %s: no se pudieron leer las direcciones para reemplazar %q (%v)", from, nombre, err)
		return nil
	}
	var reemplazadas []georoutes.SavedDirection
	for _, d := range homonimas(dirs, nombre) {
		if mismaUbicacion(d.Latitude, d.Longitude, lat, lng) {
			continue
		}
		if err := a.gr.DeleteDirection(jwt, d.ID); err != nil {
			log.Printf("[casas-repetidas] %s: no se pudo borrar la %q vieja (#%d): %v", from, d.Alias, d.ID, err)
			continue
		}
		log.Printf("[casas-repetidas] %s: la %q nueva reemplaza a la #%d (%s)", from, nombre, d.ID, calleParaElCliente(d))
		reemplazadas = append(reemplazadas, d)
	}
	return reemplazadas
}

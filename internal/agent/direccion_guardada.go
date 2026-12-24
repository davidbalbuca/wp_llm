package agent

// LA DIRECCIÓN SALE DE LA BASE, NO DE LA MEMORIA DEL BOT (24/12).
//
// Dueño: "si el bot guarda solo 24 horas debería guardar la ubicación en la base, o consultar la API de direcciones,
// con el nombre y la dirección; y al cliente no darle coordenadas sino 'te lo envío a Isabel la Católica'". El bot
// guarda la ubicación del cliente 24 h; pasado eso la pedía otra vez, aunque el cliente la tuviera guardada en el
// backend como "Casa". Del 09 al 24/12, de los que tocaron "Repetir lo mismo", 7 de 7 mandaron otra vez la misma
// ubicación; Dora (#1727) la mandó desde su Casa después de que el bot se la pidiera dos veces.
//
// Ahora, sin una ubicación reciente, primero se miran sus direcciones del backend (con su nombre y la dirección en
// palabras que arma el backend, Legible) y se le PREGUNTA con el menú de siempre "¿Te lo enviamos a Casa (Isabel la
// Católica)? [Sí, la misma / Otra dirección]". Preguntar sigue siendo la regla: el cliente puede estar en otro lado.

import (
	"strings"

	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
)

// direccionGuardadaParaOfrecer elige la dirección del backend que se le ofrece: la del punto (lat, lng) si se da (la
// del último pedido), si no la principal con nombre, si no la última con nombre. False si no tiene ninguna usable.
func (a *Agent) direccionGuardadaParaOfrecer(from string, lat, lng float64) (georoutes.SavedDirection, bool) {
	account, hay := a.store.GetAccount(from)
	if !hay || account.JWT == "" {
		return georoutes.SavedDirection{}, false
	}
	dirs, err := a.gr.GetDirections(account.JWT)
	if err != nil || len(dirs) == 0 {
		return georoutes.SavedDirection{}, false
	}
	if lat != 0 && lng != 0 {
		// Entre las que están en ese punto gana la que el cliente nombró ("Casa"), no la interna 'WhatsApp'.
		var enElPunto []georoutes.SavedDirection
		for _, d := range dirs {
			if mismaUbicacion(d.Latitude, d.Longitude, lat, lng) {
				enElPunto = append(enElPunto, d)
			}
		}
		for _, d := range enElPunto {
			if strings.TrimSpace(d.Alias) != "" && !strings.EqualFold(d.Alias, aliasInternoWhatsApp) {
				return d, true
			}
		}
		if len(enElPunto) > 0 {
			return enElPunto[0], true
		}
	}
	var conNombre []georoutes.SavedDirection
	for _, d := range dirs {
		if strings.TrimSpace(d.Alias) != "" && !strings.EqualFold(d.Alias, aliasInternoWhatsApp) &&
			d.Latitude != 0 && d.Longitude != 0 {
			conNombre = append(conNombre, d)
		}
	}
	for _, d := range conNombre {
		if d.Principal {
			return d, true
		}
	}
	if len(conNombre) > 0 {
		return conNombre[0], true // el backend las da de la más nueva a la más vieja
	}
	return georoutes.SavedDirection{}, false
}

// textoDeLaDireccion: la dirección en palabras de una guardada (la que arma el backend, o la calle si no es relleno).
func textoDeLaDireccion(d georoutes.SavedDirection) string {
	if l := strings.TrimSpace(d.Legible); l != "" {
		return l
	}
	if c := strings.TrimSpace(d.Direccion); c != "" && !conversation.EsTextoDeRelleno(c) {
		return c
	}
	return ""
}

// ofrecerDireccionGuardada deja esa dirección como la ubicación del pedido y le pregunta si va ahí. True si el menú
// salió (el pedido queda en pausa esperando "Sí, la misma" / "Otra dirección"); si no, todo queda como estaba.
func (a *Agent) ofrecerDireccionGuardada(t *turno, from string, lineas []conversation.ItemPedido, lat, lng float64) (string, bool) {
	d, ok := a.direccionGuardadaParaOfrecer(from, lat, lng)
	if !ok {
		return "", false
	}
	a.store.SetLocation(from, d.Latitude, d.Longitude)
	if texto := textoDeLaDireccion(d); texto != "" {
		a.store.SetDireccionTexto(from, texto)
	}
	instruccion, ok := a.pedirConfirmacionDireccionLineas(t, from, lineas)
	if !ok {
		a.store.ClearLocation(from)
		return "", false
	}
	return instruccion, true
}

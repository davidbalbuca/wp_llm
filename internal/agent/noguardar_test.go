package agent

import (
	"context"
	"strings"
	"testing"

	"wp-llm-gas/internal/conversation"
)

// 08/12: en 30 días, tres clientes tocaron "No, gracias" para NO guardar su dirección y el bot lo
// leyó como "no quiero el pedido". Estos tests reproducen los tres caminos por los que pasó.

// 01/12 y 05/12: con la espera de repartidor pendiente, el menú de espera tomaba el "No, gracias"
// como "cancelar" y cortaba la búsqueda. El de 05/12 terminó en no asignado y se perdió.
func TestIncidente_NoGraciasAGuardarNoCancelaLaEspera(t *testing.T) {
	const from = "593999001459"
	store := conversation.NewMemStore()
	ag := agentConEspera(store, from)
	store.SetPendingGuardarUbicacion(from, conversation.PendingGuardarUbicacion{Latitude: -2.9, Longitude: -79.0})

	for _, texto := range []string{"No, gracias", "no", "No gracias"} {
		if _, manejado := ag.ResponderMenuEspera(from, texto); manejado {
			t.Fatalf("%q lo tomó el menú de espera: cancelaría la búsqueda de un cliente que solo no quiso "+
				"guardar su dirección", texto)
		}
		if _, sigue := store.GetPendingWait(from); !sigue {
			t.Fatalf("%q: la espera se cerró", texto)
		}
	}
	// Y el de guardar lo resuelve sin tocar el pedido.
	reply, manejado := ag.ResponderGuardarUbicacion(from, "No, gracias")
	if !manejado || !strings.Contains(reply, "Sigamos con tu pedido") {
		t.Fatalf("el menú de guardar no lo resolvió: %q %v", reply, manejado)
	}
	if _, sigue := store.GetPendingWait(from); !sigue {
		t.Fatal("la espera se cerró al no guardar la ubicación")
	}
}

// Un "Cancelar" explícito, aunque esté pendiente lo de guardar, sí cancela la espera.
func TestCancelarExplicitoSiCancelaAunqueHayaGuardarPendiente(t *testing.T) {
	const from = "593999001460"
	store := conversation.NewMemStore()
	ag := agentConEspera(store, from)
	store.SetPendingGuardarUbicacion(from, conversation.PendingGuardarUbicacion{Latitude: -2.9, Longitude: -79.0})
	if _, manejado := ag.ResponderMenuEspera(from, "Cancelar"); !manejado {
		t.Fatal("\"Cancelar\" ya no cancela la espera")
	}
}

// 27/11, Raúl (#1228): el bot se había reiniciado y ya no sabía que le había preguntado si guarda la
// ubicación. Su "No, gracias" llegó suelto al modelo.
func TestIncidente_NoGraciasSinMarcaPeroConLaPreguntaEnElHistorial(t *testing.T) {
	const from = "593999006607"
	store := conversation.NewMemStore()
	ag := agentDePrueba(nil, store)
	store.AppendModel(from, "¿Quieres que guarde esta ubicación con un nombre? Así la próxima vez te lo envío "+
		"sin pedírtela de nuevo 😊 ["+BotonGuardarCasa+" / "+BotonGuardarTrabajo+" / "+BotonNoGuardar+"]")
	store.AppendModel(from, "¡Listo! Tu pedido quedó registrado ✅")

	reply, manejado := ag.ResponderGuardarUbicacion(from, "No, gracias")
	if !manejado || !strings.Contains(reply, "Sigamos con tu pedido") {
		t.Fatalf("no lo reconoció como respuesta a guardar: %q %v", reply, manejado)
	}
	if _, manejado := ag.ResponderGuardarUbicacion(from, BotonGuardarCasa); !manejado {
		t.Error("\"Guardar como Casa\" sin marca debería atenderse (y seguir con el pedido)")
	}
}

// Si el último menú con "No, gracias" fue el de cambio de color, el botón NO es para guardar.
func TestNoGraciasDeOtroMenuNoSeLoQuedaGuardar(t *testing.T) {
	const from = "593999006608"
	store := conversation.NewMemStore()
	ag := agentDePrueba(nil, store)
	store.AppendModel(from, "¿Quieres que guarde esta ubicación con un nombre? ["+BotonNoGuardar+"]")
	store.AppendModel(from, "No hay amarillo cerca, ¿te sirve blanco? [Sí, blanco / "+BotonNoCambioColor+"]")
	if _, manejado := ag.ResponderGuardarUbicacion(from, "No, gracias"); manejado {
		t.Error("se quedó con un \"No, gracias\" que era del menú de cambio de color")
	}
	// Sin ninguna pregunta de guardar en el historial, tampoco.
	vacio := conversation.NewMemStore()
	if _, manejado := agentDePrueba(nil, vacio).ResponderGuardarUbicacion(from, "No, gracias"); manejado {
		t.Error("atendió un \"No, gracias\" sin que se le haya preguntado nada")
	}
}

// 27/11 (#1228): el modelo dijo "Listo, cancelé tu pedido" ante un "No, gracias" y el candado de
// cancelación fantasma lo canceló de verdad. Si el cliente no pidió cancelar, no se cancela nada.
func TestIncidente_ElCandadoNoCancelaSiElClienteNoLoPidio(t *testing.T) {
	const from = "593999006609"
	store := conversation.NewMemStore()
	store.SetActivePedido(from, 1228)
	ag := agentIncidente(&modeloQueDice{respuestas: []string{"Listo, cancelé tu pedido 🙏"}}, store)

	res, err := ag.HandleMessage(context.Background(), from, "No, gracias")
	if err != nil {
		t.Fatal(err)
	}
	if _, sigue := store.GetActivePedido(from); !sigue {
		t.Fatal("se canceló el pedido de un cliente que solo dijo \"No, gracias\"")
	}
	if !strings.Contains(res.Texto, "sigue en curso") {
		t.Errorf("no se le dijo que su pedido sigue: %q", res.Texto)
	}
}

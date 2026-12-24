package agent

import (
	"strings"
	"testing"

	"wp-llm-gas/internal/conversation"
)

// Jorge, 24/12: tocó "Repetir lo mismo" y el bot le contestó "La última vez te lo entregamos en Benigno Vázques.
// ¿Me ayudas con tu ubicación de hoy?". Si sabemos a dónde fue, se le pregunta con el menú si va al mismo sitio.
func TestRepetirLoMismoPreguntaSiEsLaMismaDireccion(t *testing.T) {
	const from = "593999708934"
	ag, store, cuerpo := agenteQueCapturaElMenu(t, `[]`)
	store.SetAccount(from, conversation.Account{Username: "u", Password: "p", JWT: "jwt"})
	store.SetLastOrder(from, conversation.LastOrder{Producto: "GAS 15KG", Color: "BLANCO", Cantidad: 1,
		Latitude: -2.864153, Longitude: -78.963974, Direccion: "Benigno Vázques"})

	resp, manejado := ag.ResponderRepetirPedido(from, BotonRepetirPedido)
	if !manejado || resp != "" {
		t.Fatalf("tiene que mandar el menú y nada más: %q %v", resp, manejado)
	}
	if !strings.Contains(*cuerpo, "Benigno Vázques") {
		t.Fatalf("el menú tiene que decir a dónde fue la última vez: %q", *cuerpo)
	}
	if items, hay := store.GetPedidoEsperandoDireccion(from); !hay || len(items) != 1 || items[0].Color != "BLANCO" {
		t.Fatalf("el pedido queda en pausa esperando que confirme: %+v", items)
	}
	if loc, hay := store.GetLocation(from); !hay || loc.Latitude != -2.864153 {
		t.Fatal("con 'Sí, la misma' se registra a la ubicación de la última vez")
	}
	// "Otra dirección": se borra y se le pide la de hoy.
	resp, _ = ag.ConfirmarDireccion(from, BotonOtraDireccion)
	if _, hay := store.GetLocation(from); hay || !strings.Contains(resp, "ubicación") {
		t.Fatalf("con otra dirección se le pide la de ahora: %q", resp)
	}
}

// Sin saber a dónde fue la última vez, como antes: se le pide la ubicación.
func TestRepetirSinDestinoPideLaUbicacion(t *testing.T) {
	const from = "593999708935"
	ag, store, _ := agenteQueCapturaElMenu(t, `[]`)
	store.SetLastOrder(from, conversation.LastOrder{Producto: "GAS 15KG", Color: "BLANCO", Cantidad: 1})
	resp, manejado := ag.ResponderRepetirPedido(from, BotonRepetirPedido)
	if !manejado || !strings.Contains(resp, "ubicación") {
		t.Fatalf("sin destino conocido se pide la ubicación: %q", resp)
	}
}

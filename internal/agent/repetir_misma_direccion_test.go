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

// Dora, 24/12: al menú del modelo "¿Deseas lo mismo de la última vez: 1 AMARILLO a tu Casa?" contestó "Si", escrito.
// Ese sí es el botón, y como el menú ya le nombró su Casa, el pedido se registra ahí sin pedirle la ubicación.
func TestDoraUnSiAlMenuQueYaDecíaSuCasaRegistraSinPedirUbicacion(t *testing.T) {
	const from = "593999768747"
	ag, store, cuerpo := agenteQueCapturaElMenu(t, `[]`)
	store.SetAccount(from, conversation.Account{Username: "u", Password: "p", JWT: "jwt"})
	store.SetLastOrder(from, conversation.LastOrder{Producto: "GAS 15KG", Color: "AMARILLO", Cantidad: 1,
		Latitude: -2.8902558, Longitude: -78.9947904, Alias: "Casa"})
	store.AppendModel(from, "📋 ¿Deseas lo mismo de la última vez: 1 AMARILLO a tu Casa? O prefieres cambiar algo 😊 "+
		"[Repetir lo mismo / Cambiar el pedido]")

	resp, manejado := ag.ResponderRepetirPedido(from, "Si")
	if !manejado {
		t.Fatal("su 'Si' al menú de repetir lo tiene que tomar el código")
	}
	if strings.Contains(strings.ToLower(resp), "compart") || strings.Contains(strings.ToLower(resp), "tu ubicación") {
		t.Fatalf("no se le pide la ubicación: %q", resp)
	}
	if *cuerpo != "" {
		t.Fatalf("tampoco se le pregunta otra vez la dirección: %q", *cuerpo)
	}
	if loc, hay := store.GetLocation(from); !hay || loc.Latitude != -2.8902558 {
		t.Fatal("el pedido va a la ubicación de su Casa")
	}
}

// Un "sí" suelto NO es repetir si lo último que le preguntamos fue otra cosa.
func TestUnSiSueltoSinElMenuDeRepetirNoRepite(t *testing.T) {
	const from = "593999768748"
	ag, store, _ := agenteQueCapturaElMenu(t, `[]`)
	store.SetLastOrder(from, conversation.LastOrder{Producto: "GAS 15KG", Color: "AMARILLO", Cantidad: 1,
		Latitude: -2.89, Longitude: -78.99, Alias: "Casa"})
	store.AppendModel(from, "📋 ¿Deseas lo mismo de la última vez? [Repetir lo mismo / Cambiar el pedido]")
	store.AppendModel(from, "¿Quieres que guarde esta ubicación con un nombre?")
	if _, manejado := ag.ResponderRepetirPedido(from, "Si"); manejado {
		t.Fatal("el sí contesta lo último que se le preguntó, no el menú de repetir de antes")
	}
}

func TestLoMismoEscritoTambienEsRepetir(t *testing.T) {
	for _, s := range []string{"Lo mismo", "lo mismo porfa", "Eso", "lo de siempre"} {
		if !esLoMismo(s) {
			t.Errorf("%q tiene que valer como repetir", s)
		}
	}
	if esLoMismo("lo mismo pero azul") {
		t.Error("'lo mismo pero azul' no es repetir lo mismo")
	}
}

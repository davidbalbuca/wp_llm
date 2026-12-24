package agent

import (
	"strings"
	"testing"

	"wp-llm-gas/internal/conversation"
)

// La Casa de Dora en el backend: el texto guardado es relleno; el backend manda la dirección en palabras.
const casaDeDora = `[
    {"id":279,"alias":"WhatsApp","direccion":"Del Chorro 3-46, El Vecino","latitude":-2.890265,"longitude":-78.994808},
    {"id":280,"alias":"Casa","direccion":"Ubicación de Casa (compartida por WhatsApp)","principal":true,
     "latitude":-2.890265,"longitude":-78.994808,"legible":"Isabel la Católica"}
]`

// Sin ubicación reciente, antes de pedírsela se le ofrece la que tiene guardada en la base, en palabras.
func TestSinUbicacionSeLeOfreceSuCasaGuardadaEnLaBase(t *testing.T) {
	const from = "593999768750"
	ag, store, cuerpo := agenteQueCapturaElMenu(t, casaDeDora)
	store.SetAccount(from, conversation.Account{Username: "u", Password: "p", JWT: "jwt"})

	tn := &turno{}
	salida := ag.registrarPedido(tn, from, map[string]any{"color": "AMARILLO", "cantidad": float64(1)})
	if !tn.menuSent || !strings.Contains(salida, "ESPERA") {
		t.Fatalf("se le pregunta por su dirección guardada en vez de pedirle la ubicación: %q", salida)
	}
	if !strings.Contains(*cuerpo, "Casa") || !strings.Contains(*cuerpo, "Isabel la Católica") {
		t.Fatalf("el menú dice su Casa en palabras: %q", *cuerpo)
	}
	if strings.Contains(*cuerpo, "compartida") || strings.Contains(*cuerpo, "-2.89") {
		t.Fatalf("nunca el relleno ni las coordenadas: %q", *cuerpo)
	}
	if loc, hay := store.GetLocation(from); !hay || loc.Latitude != -2.890265 {
		t.Fatal("con 'Sí, la misma' el pedido va a su Casa")
	}
}

// Sin direcciones guardadas, como siempre: se le pide la ubicación.
func TestSinDireccionesGuardadasSePideLaUbicacion(t *testing.T) {
	const from = "593999768751"
	ag, store, cuerpo := agenteQueCapturaElMenu(t, `[]`)
	store.SetAccount(from, conversation.Account{Username: "u", Password: "p", JWT: "jwt"})
	salida := ag.registrarPedido(&turno{}, from, map[string]any{"color": "AMARILLO", "cantidad": float64(1)})
	if !strings.Contains(salida, "ubicación") || *cuerpo != "" {
		t.Fatalf("sin nada guardado se pide la ubicación: %q / %q", salida, *cuerpo)
	}
}

// Repetir con la Casa de Dora: el menú usa la dirección en palabras del backend, no el relleno del último pedido.
func TestRepetirUsaLaDireccionEnPalabrasDelBackend(t *testing.T) {
	const from = "593999768752"
	ag, store, cuerpo := agenteQueCapturaElMenu(t, casaDeDora)
	store.SetAccount(from, conversation.Account{Username: "u", Password: "p", JWT: "jwt"})
	store.SetLastOrder(from, conversation.LastOrder{Producto: "GAS 15KG", Color: "AMARILLO", Cantidad: 1,
		Latitude: -2.8902558, Longitude: -78.9947904, Alias: "Casa",
		Direccion: "Ubicación de Casa (compartida por WhatsApp)"})
	if _, manejado := ag.ResponderRepetirPedido(from, BotonRepetirPedido); !manejado {
		t.Fatal("no se manejó")
	}
	if !strings.Contains(*cuerpo, "Isabel la Católica") || strings.Contains(*cuerpo, "compartida") {
		t.Fatalf("menú: %q", *cuerpo)
	}
}

func TestElRellenoDeCasaNoEsUnaDireccion(t *testing.T) {
	for _, s := range []string{"Ubicación de Casa (compartida por WhatsApp)", "Ubicación compartida por WhatsApp (-2.8, -79.0)"} {
		if !conversation.EsTextoDeRelleno(s) {
			t.Errorf("%q es relleno", s)
		}
	}
	if conversation.EsTextoDeRelleno("Isabel la Católica 2-35") {
		t.Error("una calle de verdad no es relleno")
	}
	if d := (conversation.LastOrder{Alias: "Casa", Direccion: "Ubicación de Casa (compartida por WhatsApp)"}).Destino(); strings.Contains(d, "compartida") {
		t.Errorf("Destino() no puede devolver el relleno: %q", d)
	}
}

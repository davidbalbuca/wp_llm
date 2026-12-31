package agent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
)

// Sin rebote entre colores y la segunda oportunidad (31/12, cambio_color.go).

func conAvisos(ag *Agent) *[]string {
	var avisos []string
	ag.enviarTexto = func(_, texto string) error { avisos = append(avisos, texto); return nil }
	return &avisos
}

func TestElSiAnotaElCambioDeColor(t *testing.T) {
	_, srv := nuevoBackendColorPedido(t, "ok")
	ag, store, _ := clienteConPedidoAmarillo(t, srv)
	ag.OfrecerColorDelPedido(clienteAmarillo, blancoParaEl501)
	if _, manejado := ag.ResponderColorDelPedido(clienteAmarillo, "Sí, BLANCO"); !manejado {
		t.Fatal("el sí no se atendió")
	}
	c, hay := cambioDeColorVigente(store, clienteAmarillo)
	if !hay || c.Original != "AMARILLO" || c.Nuevo != "BLANCO" || c.Final {
		t.Fatalf("cambio = %+v (hay=%v)", c, hay)
	}
}

// …4439 (27/12): "Sí, blanco" → "Sí, amarillo" → "Sí, blanco". Si ya cambió y aparece su color de antes, se vuelve
// sin preguntarle.
func TestSiYaCambioYApareceSuColorDeAntesSeVuelveSinPreguntar(t *testing.T) {
	b, srv := nuevoBackendColorPedido(t, "ok")
	ag, store, menus := clienteConPedidoAmarillo(t, srv)
	avisos := conAvisos(ag)
	// Pidió BLANCO, aceptó AMARILLO (el pedido 501 está en amarillo) y ahora hay un BLANCO.
	anotarCambioDeColor(store, clienteAmarillo, "BLANCO", "AMARILLO")
	if !ag.OfrecerColorDelPedido(clienteAmarillo, blancoParaEl501) {
		t.Fatal("no se volvió al blanco")
	}
	if len(*menus) != 0 {
		t.Errorf("se le preguntó: %v", *menus)
	}
	if len(b.cambios) != 1 {
		t.Errorf("cambios en el backend = %v", b.cambios)
	}
	if len(*avisos) != 1 || !strings.Contains((*avisos)[0], "el que pediste al principio") {
		t.Errorf("avisos = %v", *avisos)
	}
	// Y ya no se le ofrece nada más (ni siquiera volver al amarillo).
	otra := OfertaColorPedido{IDPedido: 501, ColorActual: "BLANCO", ColorAlterno: "AMARILLO", IDColorAlterno: 2}
	if ag.OfrecerColorDelPedido(clienteAmarillo, otra) || len(*menus) != 0 {
		t.Errorf("después de volver se le ofreció otro cambio: %v", *menus)
	}
}

func TestDespuesDeUnCambioNoSeLeOfreceUnTercerColor(t *testing.T) {
	b, srv := nuevoBackendColorPedido(t, "ok")
	ag, store, menus := clienteConPedidoAmarillo(t, srv)
	anotarCambioDeColor(store, clienteAmarillo, "NARANJA", "AMARILLO")
	if ag.OfrecerColorDelPedido(clienteAmarillo, blancoParaEl501) {
		t.Error("se le ofreció un tercer color")
	}
	if len(*menus) != 0 || len(b.cambios) != 0 {
		t.Errorf("menús = %v, cambios = %v", *menus, b.cambios)
	}
}

func TestSiFallaLaVueltaNoSeLeDiceNada(t *testing.T) {
	_, srv := nuevoBackendColorPedido(t, "vencido")
	ag, store, _ := clienteConPedidoAmarillo(t, srv)
	avisos := conAvisos(ag)
	anotarCambioDeColor(store, clienteAmarillo, "BLANCO", "AMARILLO")
	if ag.OfrecerColorDelPedido(clienteAmarillo, blancoParaEl501) || len(*avisos) != 0 {
		t.Errorf("avisos = %v", *avisos)
	}
}

// …4231 (29/12): dijo "No, espero NARANJA"; una persona le escribió "si me dices blanco te entrego un blanco ahora".
func TestSegundaOportunidadEscribeElColorYSeCambia(t *testing.T) {
	b, srv := nuevoBackendColorPedido(t, "ok")
	ag, store, _ := clienteConPedidoAmarillo(t, srv)
	ag.OfrecerColorDelPedido(clienteAmarillo, blancoParaEl501)
	ag.ResponderColorDelPedido(clienteAmarillo, "No, espero AMARILLO")
	reply, manejado := ag.ResponderColorDelPedido(clienteAmarillo, "Ok blanco por favor")
	if !manejado || !strings.HasPrefix(reply, "Listo, cambié tu pedido a BLANCO") {
		t.Fatalf("respuesta = %q (manejado=%v)", reply, manejado)
	}
	if len(b.cambios) != 1 {
		t.Errorf("cambios = %v", b.cambios)
	}
	if _, hay := cambioDeColorVigente(store, clienteAmarillo); !hay {
		t.Error("el cambio no quedó anotado")
	}
	// Se consume: otro "blanco" ya no cambia nada.
	if _, manejado := ag.ResponderColorDelPedido(clienteAmarillo, "blanco"); manejado {
		t.Error("la segunda oportunidad se usó dos veces")
	}
}

func TestSegundaOportunidadNoTomaUnNoNiUnaPregunta(t *testing.T) {
	_, srv := nuevoBackendColorPedido(t, "ok")
	ag, _, _ := clienteConPedidoAmarillo(t, srv)
	ag.OfrecerColorDelPedido(clienteAmarillo, blancoParaEl501)
	ag.ResponderColorDelPedido(clienteAmarillo, "No, espero AMARILLO")
	for _, texto := range []string{"no quiero blanco", "¿el blanco es igual?", "gracias"} {
		if _, manejado := ag.ResponderColorDelPedido(clienteAmarillo, texto); manejado {
			t.Errorf("%q lo tomó la segunda oportunidad", texto)
		}
	}
}

func TestAlTerminarElPedidoSeOlvidaElCambio(t *testing.T) {
	_, srv := nuevoBackendColorPedido(t, "ok")
	_, store, _ := clienteConPedidoAmarillo(t, srv)
	anotarCambioDeColor(store, clienteAmarillo, "BLANCO", "AMARILLO")
	OlvidarColorDelPedido(store, clienteAmarillo, 501)
	if _, hay := cambioDeColorVigente(store, clienteAmarillo); hay {
		t.Error("el próximo pedido heredaría el cambio")
	}
}

func TestPideElColor(t *testing.T) {
	for texto, quiero := range map[string]bool{
		"blanco": true, "Sí, blanco": true, "BLANCO por favor": true, "ok el blanco": true,
		"no quiero blanco": false, "amarillo": false, "¿y el blanco cuánto cuesta?": false,
		"bueno pues mándeme nomás el blanco que ya": false,
	} {
		if got := pideElColor(texto, "BLANCO"); got != quiero {
			t.Errorf("pideElColor(%q) = %v", texto, got)
		}
	}
}

// ---- en la espera de una búsqueda ----

func TestEnLaEsperaSiYaCambioYApareceSuColorDeAntesSeVuelveSinPreguntar(t *testing.T) {
	const from = "593999020001"
	b := nuevoBackendMasRapido(t, blancoMasRapido)
	ag, store, menus := agenteEsperandoAmarilloCon(t, b, from)
	avisos := conAvisos(ag)
	anotarCambioDeColor(store, from, "BLANCO", "AMARILLO") // pidió blanco y aceptó amarillo
	ag.revisarColorAlternoEnEspera(from, "jwt", -2.9, -79.0, time.Now())
	if len(*menus) != 0 {
		t.Errorf("se le preguntó: %v", *menus)
	}
	if len(*avisos) != 1 || !strings.Contains((*avisos)[0], "el que pediste al principio") {
		t.Errorf("avisos = %v", *avisos)
	}
	if c, _ := cambioDeColorVigente(store, from); !c.Final {
		t.Error("después de volver se le seguiría ofreciendo")
	}
}

func TestEnLaEsperaDespuesDeUnCambioNoSeOfreceOtroColor(t *testing.T) {
	const from = "593999020002"
	b := nuevoBackendMasRapido(t, blancoMasRapido)
	ag, store, menus := agenteEsperandoAmarilloCon(t, b, from)
	anotarCambioDeColor(store, from, "NARANJA", "AMARILLO")
	ag.revisarColorAlternoEnEspera(from, "jwt", -2.9, -79.0, time.Now())
	if len(*menus) != 0 {
		t.Errorf("se le ofreció un tercer color: %v", *menus)
	}
	if w, _ := store.GetPendingWait(from); !w.ColorAlternoOfrecido {
		t.Error("se le seguiría preguntando al backend en cada vuelta")
	}
}

func TestEnLaEsperaElNoLlevaLaSegundaOportunidad(t *testing.T) {
	const from = "593999020003"
	b := nuevoBackendMasRapido(t, blancoMasRapido)
	ag, _, _ := agenteEsperandoAmarilloCon(t, b, from)
	ag.revisarColorAlternoEnEspera(from, "jwt", -2.9, -79.0, time.Now())
	reply, manejado := ag.ResponderCambioColor(from, BotonSeguirEsperando)
	if !manejado || !strings.Contains(reply, "escríbeme *BLANCO*") || !strings.Contains(reply, "solo cambia el color del tanque") {
		t.Errorf("respuesta = %q", reply)
	}
}

// Aceptó otro color: se cerró su búsqueda y se registró otra. La goroutine que seguía la vieja la veía CANCELADA y
// borraba la espera NUEVA (el candado no deja arrancar otra goroutine). Ahora sigue a la nueva.
func TestLaEsperaSigueALaBusquedaNueva(t *testing.T) {
	antes := intervaloBusqueda
	intervaloBusqueda = 20 * time.Millisecond
	defer func() { intervaloBusqueda = antes }()

	const from = "593999020004"
	var mu sync.Mutex
	var consultadas []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "login"):
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":{"access":"jwt","refresh":"r"}}`))
		case strings.Contains(r.URL.Path, "estadoBusquedaConductor"):
			cuerpo, _ := io.ReadAll(r.Body)
			mu.Lock()
			consultadas = append(consultadas, string(cuerpo))
			mu.Unlock()
			estado := georoutes.BusquedaCancelado
			if strings.Contains(string(cuerpo), "86") {
				estado = "BUSCANDO"
			}
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":{"estado":"` + estado + `"}}`))
		default:
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":{}}`))
		}
	}))
	defer srv.Close()
	store := conversation.NewMemStore()
	store.SetAccount(from, conversation.Account{Username: "u", Password: "p"})
	store.SetLocation(from, -2.88, -79.06)
	w := esperaDePrueba()
	w.IDBusqueda = 85
	store.SetPendingWait(from, w)
	ag := agentDePrueba(nil, store)
	ag.cfg.UsarBusquedaBackend = true
	ag.gr = georoutes.NewClient(srv.URL)
	ag.RetomarEsperas()
	// Aceptó otro color: la espera ahora es de la búsqueda 86.
	nueva := esperaDePrueba()
	nueva.IDBusqueda = 86
	store.SetPendingWait(from, nueva)

	time.Sleep(150 * time.Millisecond)
	actual, sigue := store.GetPendingWait(from)
	store.ClearPendingWait(from) // termina la goroutine
	if !sigue || actual.IDBusqueda != 86 {
		t.Fatalf("la espera nueva se borró (sigue=%v, %+v)", sigue, actual)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(consultadas) == 0 || !strings.Contains(consultadas[len(consultadas)-1], "86") {
		t.Errorf("no se siguió la búsqueda nueva: %v", consultadas)
	}
}

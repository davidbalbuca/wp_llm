package agent

// 15/12, Ana María (…7908). Recibió su gas a las 14:10 y lo calificó con 5. Después:
//
//	ella: "Muchas gracias, son eficientes 👍"
//	bot:  "¿Te gustaría hacer un pedido? Te envío lo mismo de la última vez…"
//	ella: "El próximo pedido será amarillo, porque tengo 1 cilindro blanco y otro amarillo 💛"
//	bot:  "¿Cuántos cilindros AMARILLOS necesitas?"          ella: "1"
//	bot:  registra la búsqueda 1243 (1 amarillo + 1 blanco), ofrecida a dos repartidores
//	ella: "No, ahora no 🙂‍↔️"   -> el modelo vuelve a registrar y le dice "ya estamos buscando"
//	ella: "Cancelar ❌"          -> "tu pedido aún no se había registrado, no hay nada que cancelar"
//	ella: "Cancelar"             -> No asignados + ticket #385 "Pedido sin conductor"
//
// Cada paso, cubierto aquí.

import (
	"strings"
	"testing"
	"time"

	"wp-llm-gas/internal/conversation"
)

func TestCancelarConEmojiEsCancelar(t *testing.T) {
	for _, texto := range []string{"Cancelar ❌", "cancelar ❌❌", "❌ Cancelar", "Cancela el pedido 🙏"} {
		if !pideCancelarPedido(texto) {
			t.Errorf("%q no se reconoce como cancelar", texto)
		}
	}
}

func TestNoAhoraNoEsUnNo(t *testing.T) {
	for _, texto := range []string{"No, ahora no 🙂‍↔️", "ahora no", "Todavía no", "no ahorita"} {
		if !esNegativa(normalizarRespuesta(texto)) {
			t.Errorf("%q no se reconoce como un no", texto)
		}
	}
}

// Con la búsqueda abierta y SIN haberle ofrecido esperar todavía, su "no" cancela el pedido entero:
// se cierra la búsqueda en el backend, sin No asignados ni ticket, y se le dice que no le llega nada.
func TestNoAhoraNoAntesDeOfrecerEsperarCancelaSinTicket(t *testing.T) {
	const from = "593999151201"
	esp := nuevoEspiaDeBusqueda(t)
	ag, store := agenteConBusquedaAbierta(t, esp, from, 1243)

	msg, manejado := ag.ResponderMenuEspera(from, "No, ahora no 🙂‍↔️")
	if !manejado {
		t.Fatal("el \"No, ahora no\" pasó al modelo, que siguió buscando repartidor")
	}
	if _, sigue := store.GetPendingWait(from); sigue {
		t.Error("la búsqueda sigue viva en el bot")
	}
	if esp.cuantasCerradas() != 1 {
		t.Errorf("la búsqueda del backend no se cerró (cerradas=%d)", esp.cuantasCerradas())
	}
	bajo := strings.ToLower(msg)
	if !strings.Contains(bajo, "cancelé tu pedido") || strings.Contains(bajo, "anotado") {
		t.Errorf("el mensaje no le dice que se canceló (o promete retomarlo): %q", msg)
	}
}

// "Cancelar ❌" por el camino del código hace lo mismo.
func TestCancelarConEmojiConBusquedaAbierta(t *testing.T) {
	const from = "593999151202"
	esp := nuevoEspiaDeBusqueda(t)
	ag, store := agenteConBusquedaAbierta(t, esp, from, 1243)

	msg, manejado := ag.ResponderCancelacion(from, "Cancelar ❌")
	if !manejado {
		t.Fatal("\"Cancelar ❌\" pasó al modelo")
	}
	if _, sigue := store.GetPendingWait(from); sigue || esp.cuantasCerradas() != 1 {
		t.Errorf("no se cerró la búsqueda (espera viva=%v, cerradas=%d)", sigue, esp.cuantasCerradas())
	}
	if strings.Contains(strings.ToLower(msg), "no hay nada que cancelar") {
		t.Errorf("le dice que no hay nada que cancelar con la búsqueda abierta: %q", msg)
	}
}

// Y si el MODELO llama a cancelar_pedido con la búsqueda abierta, la herramienta la cierra en vez de
// contestar "no tiene un pedido activo".
func TestHerramientaCancelarVeLaBusquedaAbierta(t *testing.T) {
	const from = "593999151203"
	esp := nuevoEspiaDeBusqueda(t)
	ag, store := agenteConBusquedaAbierta(t, esp, from, 1243)

	texto, motivo := ag.cancelarPedidoConMotivo(from)
	if motivo != cancelacionHecha {
		t.Fatalf("la herramienta no canceló (motivo %v): %q", motivo, texto)
	}
	if _, sigue := store.GetPendingWait(from); sigue || esp.cuantasCerradas() != 1 {
		t.Errorf("no se cerró la búsqueda (espera viva=%v, cerradas=%d)", sigue, esp.cuantasCerradas())
	}
}

func TestElProximoPedidoNoEsUnPedido(t *testing.T) {
	casos := map[string]struct {
		color string
		es    bool
	}{
		"El próximo pedido será amarillo, porque tengo 1 cilindro blanco y otro amarillo 💛": {"AMARILLO", true},
		"Para la próxima vez me trae el azul":                                               {"AZUL", true},
		"La próxima será blanco":                                                            {"BLANCO", true},
		"Quiero el próximo pedido ahora, 1 amarillo":                                        {"", false},
		"1 cilindro amarillo":                                                               {"", false},
		"¿El próximo pedido puede ser amarillo?":                                            {"", false},
		"Necesito gas, el próximo pedido sale de mi cuenta":                                 {"", false},
	}
	for texto, quiere := range casos {
		color, es := hablaDelProximoPedido(texto)
		if es != quiere.es || color != quiere.color {
			t.Errorf("%q: (%q, %v), se esperaba (%q, %v)", texto, color, es, quiere.color, quiere.es)
		}
	}
}

func TestProximoPedidoSeAnotaSinAbrirPedido(t *testing.T) {
	const from = "593999151204"
	store := conversation.NewMemStore()
	ag := agentDePrueba(nil, store)

	msg, manejado := ag.ResponderProximoPedido(from, "El próximo pedido será amarillo, porque tengo 1 cilindro blanco y otro amarillo 💛")
	if !manejado {
		t.Fatal("se mandó al modelo, que lo tomó como pedido")
	}
	if !strings.Contains(msg, "amarillo") || !strings.Contains(msg, "Anotado") {
		t.Errorf("respuesta inesperada: %q", msg)
	}
	if p, hay := store.GetPedidoEnCurso(from); hay && !p.Vacio() {
		t.Errorf("quedó un pedido a medio armar: %+v", p)
	}

	// Con una búsqueda abierta no se mete: eso lo atiende el flujo de la espera.
	store.SetPendingWait(from, conversation.PendingWait{IDProducto: 1, Cantidad: 1})
	if _, manejado := ag.ResponderProximoPedido(from, "La próxima será blanco"); manejado {
		t.Error("tomó el turno con una búsqueda abierta")
	}
}

// Recién entregado: el prompt NO le ofrece repetir el pedido y le dice al modelo que no venda.
func TestRecienEntregadoNoSeLeOfreceOtro(t *testing.T) {
	const from = "593999151205"
	store := conversation.NewMemStore()
	store.SetLastOrder(from, conversation.LastOrder{Producto: "GAS 15KG", Color: "BLANCO", Cantidad: 1})
	ag := agentDePrueba(nil, store)

	_, antes := ag.construirSistema(from)
	if !strings.Contains(antes, "ÚLTIMO PEDIDO DEL CLIENTE") {
		t.Fatal("sin entrega reciente el prompt debería ofrecer repetir (precondición)")
	}

	MarcarEntregado(from)
	t.Cleanup(func() { entregados.Delete(from) })
	_, despues := ag.construirSistema(from)
	if strings.Contains(despues, "ÚLTIMO PEDIDO DEL CLIENTE") {
		t.Error("recién entregado y el prompt sigue pidiendo ofrecer repetir el pedido")
	}
	if !strings.Contains(despues, "PEDIDO RECIÉN ENTREGADO") {
		t.Error("el prompt no le avisa al modelo que el cliente acaba de recibir su gas")
	}

	// Pasada la ventana, vuelve a ofrecerse.
	entregados.Store(from, time.Now().Add(-VentanaRecienEntregado-time.Minute))
	if _, recien := recienEntregado(from); recien {
		t.Error("la marca no vence")
	}
}

func TestTextoDeDias(t *testing.T) {
	casos := []struct {
		dias []int
		dice string
	}{
		{[]int{1, 5}, "lunes y viernes"},
		{[]int{2, 3}, "martes y miércoles"},
		{[]int{1, 3, 5}, "lunes, miércoles y viernes"},
		{[]int{1, 2, 3, 4, 5, 6}, "lunes a sábado"},
		{[]int{7}, "domingo"},
	}
	for _, c := range casos {
		dias := map[int]bool{}
		for _, d := range c.dias {
			dias[d] = true
		}
		if got := textoDeDias(dias); got != c.dice {
			t.Errorf("%v: %q, se esperaba %q", c.dias, got, c.dice)
		}
	}
}

package agent

import (
	"strings"
	"testing"

	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
)

// Jorge, 24/12 (#1711): a las 07:58:53 le llegó "✅ ¡Tu repartidor aceptó tu pedido!" (del backend) y en el mismo
// segundo "Estoy confirmando con el repartidor más cercano, en un momento te aviso quién va".
func TestSiYaSabeQueAceptoNoSeLeDiceQueSeEstaConfirmando(t *testing.T) {
	w := conversation.PendingWait{Cantidad: 1, ProductoNombre: "GAS 15KG", ColorNombre: "BLANCO"}
	res := &georoutes.OrderResult{IDPedido: 1711, Total: 3.5, FormaPago: "Efectivo"}
	ag := agentDePrueba(nil, conversation.NewMemStore())

	sinSaber := textoDelAviso(ag, w, res, true, false, false)
	if !strings.Contains(sinSaber, "confirmando") {
		t.Fatalf("si todavía no sabe, se le dice que estamos confirmando: %q", sinSaber)
	}
	yaSabe := textoDelAviso(ag, w, res, true, false, true)
	if strings.Contains(yaSabe, "confirmando") || strings.Contains(yaSabe, "te aviso quién va") {
		t.Fatalf("ya sabe quién va: %q", yaSabe)
	}
	if !strings.Contains(yaSabe, "#1711") || !strings.Contains(yaSabe, "$3.50") {
		t.Fatalf("igual va con lo que pidió y cuánto paga: %q", yaSabe)
	}
}

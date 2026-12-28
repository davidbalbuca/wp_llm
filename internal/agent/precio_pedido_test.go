package agent

import (
	"strings"
	"testing"

	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
)

// Dueño, 16/12: "le debía haber dicho: he confirmado tu pedido, 2 gases blancos, 7 USD, 3.50 x 2".
// Los repartidores llegaban y el cliente pedía rebaja: 87 de 99 pedidos del bot no vieron el precio.
func TestConfirmacionDeLaBusquedaTraeElPrecioConDetalle(t *testing.T) {
	w := conversation.PendingWait{IDProducto: 1, Cantidad: 2, ProductoNombre: "GAS 15KG", ColorNombre: "BLANCO"}
	res := &georoutes.OrderResult{IDPedido: 1286, ConductorAsignado: "ALEX", Placa: "LBX-0938",
		Total: 7, FormaPago: "EFECTIVO"}
	msg := mensajeAsignado(&Agent{}, w, res)
	for _, dato := range []string{"Tu pedido está confirmado (#1286)", "📦 2 x GAS 15KG BLANCO",
		"💵 Total a pagar: *$7.00* (2 x $3.50) · Efectivo", "👤 Repartidor: ALEX"} {
		if !strings.Contains(msg, dato) {
			t.Errorf("falta %q en:\n%s", dato, msg)
		}
	}
	if strings.Index(msg, "Total a pagar") > strings.Index(msg, "Repartidor") {
		t.Errorf("el precio va con el pedido, antes del repartidor:\n%s", msg)
	}
}

func TestUnCilindroSinCadaUno(t *testing.T) {
	if got := lineaPrecio(3.5, []int{1}, "EFECTIVO"); got != "💵 Total a pagar: *$3.50* · Efectivo" {
		t.Errorf("got %q", got)
	}
}

// Con dos colores no se inventa un "c/u": el total es lo que manda el backend.
func TestVariosColoresSoloElTotal(t *testing.T) {
	if got := lineaPrecio(10.5, []int{2, 1}, ""); got != "💵 Total a pagar: *$10.50*" {
		t.Errorf("got %q", got)
	}
}

// Sin total del backend (versión vieja) no se escribe un precio de mentira.
func TestSinTotalNoSePrometeUnPrecio(t *testing.T) {
	w := conversation.PendingWait{IDProducto: 1, Cantidad: 1, ProductoNombre: "GAS 15KG", ColorNombre: "BLANCO"}
	if msg := mensajeAsignado(&Agent{}, w, &georoutes.OrderResult{IDPedido: 1}); strings.Contains(msg, "$") {
		t.Errorf("sin total no va precio:\n%s", msg)
	}
}

func TestPorConfirmarTambienTraeElPrecio(t *testing.T) {
	w := conversation.PendingWait{IDProducto: 1, Cantidad: 2, ProductoNombre: "GAS 15KG", ColorNombre: "AMARILLO"}
	got := detalleYPrecio(w, &georoutes.OrderResult{Total: 7, FormaPago: "EFECTIVO"})
	if got != "📦 2 x GAS 15KG AMARILLO\n💵 Total a pagar: *$7.00* (2 x $3.50) · Efectivo\n" {
		t.Errorf("got %q", got)
	}
}

// Caso del 28/12: el aviso "tu repartidor aceptó" (el que recibe casi todo pedido) ahora trae el precio.
func TestAvisoRepartidorAceptoConPrecio(t *testing.T) {
	aviso := ConPrecio(MensajeRepartidorAcepto("JUAN MANUEL", "ADX-0123", 8, ""), LineaPrecio(7, []int{2}, "EFECTIVO"))
	if !strings.HasSuffix(aviso, "💵 Total a pagar: *$7.00* (2 x $3.50) · Efectivo") {
		t.Fatalf("sin el precio al final: %q", aviso)
	}
	if !strings.HasPrefix(aviso, "✅ ¡Tu repartidor aceptó tu pedido") {
		t.Fatalf("cambió el aviso: %q", aviso)
	}
}

func TestSinTotalElAvisoQuedaIgual(t *testing.T) {
	base := MensajeRepartidorAcepto("JUAN", "", 0, "")
	if got := ConPrecio(base, LineaPrecio(0, nil, "")); got != base {
		t.Fatalf("backend viejo (sin total): el aviso no debe cambiar: %q", got)
	}
}

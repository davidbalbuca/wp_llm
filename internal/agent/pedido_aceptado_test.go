package agent

import (
	"strings"
	"testing"

	"wp-llm-gas/internal/config"
	"wp-llm-gas/internal/conversation"
)

// Esperanza Pesantez, 24/12: el #1715 se aceptó y el aviso llegó por el backend; la ficha de "1 amarillo" siguió
// viva y su "Listo" de las 10:05 creó el #1718 (mismo lugar, dos cilindros). Con el aviso del backend el pedido
// queda activo y la guarda de registrarPedido no crea otro.
func TestElAvisoDelBackendDejaElPedidoActivoYNoSeDuplica(t *testing.T) {
	store := conversation.NewMemStore()
	ag := agentDePrueba(nil, store)
	ag.cfg = config.Config{BotHorarioInicio: "00:00", BotHorarioFin: "23:59", BotDiasLaborables: "1-7"}
	const from = "593999007226"
	store.SetPedidoEnCurso(from, conversation.PedidoEnCurso{Color: "AMARILLO", Cantidad: 1, Flujo: conversation.FlujoInmediato})
	store.SetPendingWait(from, conversation.PendingWait{IDBusqueda: 1588, Cantidad: 1, ColorNombre: "BLANCO"})

	AnotarPedidoAceptado(store, from, 1715, true)

	if id, hay := store.GetActivePedido(from); !hay || id != 1715 {
		t.Fatalf("el #1715 tiene que quedar activo, quedó %d %v", id, hay)
	}
	if p, hay := store.GetPedidoEnCurso(from); hay && !p.Vacio() {
		t.Fatalf("la ficha vieja de amarillo tiene que borrarse: %+v", p)
	}
	if _, hay := store.GetPendingWait(from); hay {
		t.Fatal("la espera ya se resolvió")
	}
	if tel, _ := store.GetOrderPhone(1715); tel != from {
		t.Fatalf("el teléfono del pedido: %q", tel)
	}
	// Su "Listo" ya no crea otro pedido.
	salida := ag.registrarPedido(&turno{}, from, map[string]any{"color": "AMARILLO", "cantidad": 1})
	if !strings.Contains(salida, "YA tiene el pedido #1715") {
		t.Fatalf("se habría creado otro pedido: %s", salida)
	}
}

// Un cambio de repartidor (no es el primer aviso) no le toca la espera: puede ser de otra cosa.
func TestElCambioDeRepartidorNoTocaLaEspera(t *testing.T) {
	store := conversation.NewMemStore()
	const from = "593999007226"
	store.SetPendingWait(from, conversation.PendingWait{IDBusqueda: 9, Cantidad: 1})
	AnotarPedidoAceptado(store, from, 1715, false)
	if _, hay := store.GetPendingWait(from); !hay {
		t.Fatal("un aviso de reasignación no suelta la espera")
	}
	if id, _ := store.GetActivePedido(from); id != 1715 {
		t.Fatal("pero el pedido sí queda activo")
	}
}

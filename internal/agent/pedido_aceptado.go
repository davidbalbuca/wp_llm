package agent

import (
	"log"

	"wp-llm-gas/internal/conversation"
)

// AnotarPedidoAceptado deja al cliente con su pedido VIVO cuando el aviso de "tu repartidor aceptó" llega del
// BACKEND (/internal/order-reassigned) y no de la espera del propio bot (24/12).
//
// Esperanza Pesantez, 24/12: pidió amarillo, aceptó el blanco del respaldo y el #1715 se creó y se aceptó. El
// aviso le llegó por el backend (desde el 21/12 el backend se lo manda siempre), pero ese camino solo le escribía:
// no anotaba el pedido activo ni borraba la ficha de "1 amarillo" a medio armar. A las 10:05, con el #1715 en
// camino, ella escribió "Listo" y el bot registró la ficha vieja como un pedido nuevo: el #1718, mismo lugar,
// mismo repartidor, dos cilindros. La guarda de registrarPedido ("ya tiene el pedido activo") no lo frenó porque
// el #1715 nunca quedó anotado como activo.
//
// Hace lo mismo que avisarRepartidorAsignado con el estado: el pedido activo, su teléfono, la ficha borrada. La
// ESPERA se suelta solo en el primer aviso (es la que se resolvió); en un cambio de repartidor no se toca.
func AnotarPedidoAceptado(store conversation.Store, phone string, pedidoID int, primerAviso bool) {
	if phone == "" || pedidoID <= 0 {
		return
	}
	store.SetOrderPhone(pedidoID, phone)
	if previo, hay := store.GetActivePedido(phone); !hay || previo != pedidoID {
		store.SetActivePedido(phone, pedidoID)
		log.Printf("[pedido] %s: el #%d queda activo (aviso del backend)", phone, pedidoID)
	}
	store.ClearPedidoEnCurso(phone)
	if primerAviso {
		store.ClearPendingWait(phone)
	}
}

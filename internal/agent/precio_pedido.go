package agent

import (
	"fmt"
	"strings"
)

// textoPrecio es CUÁNTO paga el cliente, con el detalle: "$7.00 (2 x $3.50) · Efectivo".
//
// Dueño, 16/12: "de lo que me cuentan los conductores, ya llegan a entregar y ahí le dicen que les
// bajen el precio y cosas así que no sabían". De los 99 pedidos del bot del 01/12 al 16/12, 87 no
// vieron el precio en ningún mensaje: el aviso "Tu pedido está confirmado" (72 de ellos) decía
// producto, repartidor y placa, pero no el valor.
//
// El total es el del BACKEND (los cuatro rubros, con listas de precios): el bot es un canal, no la
// fuente de los precios. El "c/u" solo va con UNA línea, que es cuando el total entre la cantidad
// es de verdad el precio de cada cilindro. Vacío si no hay total.
func textoPrecio(total float64, cantidades []int, formaPago string) string {
	if total <= 0 {
		return ""
	}
	s := fmt.Sprintf("$%.2f", total)
	if len(cantidades) == 1 && cantidades[0] > 1 {
		s += fmt.Sprintf(" (%d x $%.2f)", cantidades[0], total/float64(cantidades[0]))
	}
	if fp := strings.TrimSpace(formaPago); fp != "" {
		s += " · " + strings.ToUpper(fp[:1]) + strings.ToLower(fp[1:])
	}
	return s
}

// lineaPrecio es el renglón del mensaje al cliente: "💵 Total a pagar: *$7.00* (2 x $3.50) · Efectivo".
func lineaPrecio(total float64, cantidades []int, formaPago string) string {
	t := textoPrecio(total, cantidades, formaPago)
	if t == "" {
		return ""
	}
	monto := fmt.Sprintf("$%.2f", total)
	return "💵 Total a pagar: *" + monto + "*" + strings.TrimPrefix(t, monto)
}

// LineaPrecio es lineaPrecio para quien está fuera del paquete (el aviso "tu repartidor aceptó" de main.go).
func LineaPrecio(total float64, cantidades []int, formaPago string) string {
	return lineaPrecio(total, cantidades, formaPago)
}

// ConPrecio agrega el renglón del precio al final de un aviso. Sin precio (backend viejo o sin total), el aviso
// queda igual.
//
// Dueño, 28/12: "no está mandando el precio el bot nuevamente". Del 26 al 28/12, de 78 avisos de pedido solo 1
// tenía el precio: casi todos los pedidos llegan por "✅ ¡Tu repartidor aceptó tu pedido…!" (el backend avisa
// cuando el conductor toma la oferta) y ese aviso nunca lo llevó.
func ConPrecio(aviso, precio string) string {
	if strings.TrimSpace(precio) == "" {
		return aviso
	}
	return strings.TrimRight(aviso, "\n ") + "\n\n" + precio
}

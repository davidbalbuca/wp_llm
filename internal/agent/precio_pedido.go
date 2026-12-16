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

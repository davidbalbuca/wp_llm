package georoutes

import (
	"encoding/json"
	"fmt"
)

// EnlacePedidoWeb pide al backend el enlace CORTO para pedir gas desde la página web (/p/...), con el JWT del
// cliente (POST /enlacePedidoWeb/). Vacío si el backend no lo da.
func (c *Client) EnlacePedidoWeb(jwt string) (string, error) {
	raw, err := c.post("/enlacePedidoWeb/", map[string]any{}, jwt)
	if err != nil {
		return "", err
	}
	var r struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", fmt.Errorf("respuesta del enlace no válida: %w", err)
	}
	return r.URL, nil
}

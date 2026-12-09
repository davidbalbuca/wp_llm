package georoutes

import (
	"encoding/json"
	"fmt"
)

// Cobertura consultable y color alterno (specs/cobertura-y-color-alterno.md). Los tres
// endpoints son de solo lectura y sin JWT: información pública, como el catálogo.

// ZonaCobertura es una zona atendida con sus parroquias, tal como la devuelve el backend.
type ZonaCobertura struct {
	Zona       string   `json:"zona"`
	Parroquias []string `json:"parroquias"`
}

type respuestaZonas struct {
	HayCobertura bool            `json:"hay_cobertura"`
	Zonas        []ZonaCobertura `json:"zonas"`
}

// GetCoverageZones trae las zonas con cobertura activa (GET /getCoverageZones/).
func (c *Client) GetCoverageZones() (bool, []ZonaCobertura, error) {
	res, err := c.get("/getCoverageZones/")
	if err != nil {
		return false, nil, err
	}
	var data respuestaZonas
	if err := json.Unmarshal(res, &data); err != nil {
		return false, nil, fmt.Errorf("respuesta de zonas no válida del backend: %w", err)
	}
	return data.HayCobertura, data.Zonas, nil
}

// ResultadoCobertura dice si un punto cae dentro de un sector activo.
type ResultadoCobertura struct {
	Cubierto bool   `json:"cubierto"`
	Sector   string `json:"sector"`
	Zona     string `json:"zona"`
}

// CheckCoverage verifica la ubicación ANTES de seguir con el pedido (POST /checkCoverage/). El
// teléfono viaja para que, fuera de zona, el backend registre la demanda (DemandaFueraDeZona).
func (c *Client) CheckCoverage(latitude, longitude float64, telefono string) (ResultadoCobertura, error) {
	res, err := c.post("/checkCoverage/", map[string]any{
		"latitude":  latitude,
		"longitude": longitude,
		"telefono":  telefono,
	}, "")
	if err != nil {
		return ResultadoCobertura{}, err
	}
	var data ResultadoCobertura
	if err := json.Unmarshal(res, &data); err != nil {
		return ResultadoCobertura{}, fmt.Errorf("respuesta de cobertura no válida del backend: %w", err)
	}
	return data, nil
}

// AlternativaColor es un color equivalente al pedido que SÍ tiene conductor con stock.
// Minutos es lo que se le dice al cliente (con el margen de siempre); nil si el OSRM no respondió.
type AlternativaColor struct {
	IDColor     int    `json:"idcolor"`
	Color       string `json:"color"`
	Conductores int    `json:"conductores"`
	Minutos     *int   `json:"minutos,omitempty"`
	// Solo en MasRapido: en cuánto llegaría el primero del color que pidió.
	MinutosTuColor *int `json:"minutos_tu_color,omitempty"`
}

// Alternativas es la respuesta completa de checkColorAlternatives. Son DOS preguntas distintas y
// nunca vienen las dos a la vez:
//   - Lista ("alternativas"): NADIE puede llevar su color; estos equivalentes sí.
//   - MasRapido ("mas_rapido"): SÍ hay de su color, pero ninguno lo tomó y uno equivalente se lo
//     puede llevar (09/12: el bot solo leía la lista, así que bastaba que existiera un repartidor
//     de su color -aunque no contestara- para que nunca se le ofreciera el blanco que estaba cerca).
type Alternativas struct {
	Lista     []AlternativaColor `json:"alternativas"`
	MasRapido *AlternativaColor  `json:"mas_rapido"`
}

// AlternativasDeColor consulta POST /checkColorAlternatives/. Con el jwt del cliente el backend
// sabe cuál es su búsqueda: quién ya la rechazó y si ya pasaron los anillos sin que nadie la tome
// (entonces ofrece el equivalente aunque el de su color esté más cerca). Sin jwt contesta como si
// el pedido recién empezara.
func (c *Client) AlternativasDeColor(jwt string, latitude, longitude float64, idproducto, idcolor, cantidad int) (Alternativas, error) {
	var data Alternativas
	res, err := c.post("/checkColorAlternatives/", map[string]any{
		"latitude":   latitude,
		"longitude":  longitude,
		"idproducto": idproducto,
		"idcolor":    idcolor,
		"cantidad":   cantidad,
	}, jwt)
	if err != nil {
		return data, err
	}
	if err := json.Unmarshal(res, &data); err != nil {
		return data, fmt.Errorf("respuesta de alternativas no válida del backend: %w", err)
	}
	return data, nil
}

// CheckColorAlternatives consulta, tras un pedido sin conductor, si algún color equivalente SÍ
// tiene conductor (POST /checkColorAlternatives/). Usa la misma función de las 5 compuertas, así
// que una alternativa devuelta es real: conductor activo, en zona, con producto y stock.
// Solo la lista "nadie tiene tu color" y sin jwt: es la pregunta ANTES de registrar el pedido.
func (c *Client) CheckColorAlternatives(latitude, longitude float64, idproducto, idcolor, cantidad int) ([]AlternativaColor, error) {
	data, err := c.AlternativasDeColor("", latitude, longitude, idproducto, idcolor, cantidad)
	return data.Lista, err
}

// Equivalencias son los cambios de color que el negocio acepta, por NOMBRE. PorColor va en
// ambos sentidos (lo normaliza el backend), así que se consulta con el color que el cliente
// tenga sin importar cómo se guardó el par.
type Equivalencias struct {
	Pares []struct {
		ColorA string `json:"color_a"`
		ColorB string `json:"color_b"`
	} `json:"pares"`
	PorColor map[string][]string `json:"por_color"`
}

// GetColorEquivalences trae los cambios de color configurados (GET /getColorEquivalences/).
//
// Hermano de CheckColorAlternatives, que responde otra pregunta: esa dice si hay CONDUCTOR con
// stock de un equivalente y por eso necesita lat/lng. Esta dice si el cambio ESTÁ CONFIGURADO,
// que es lo que el cliente pregunta ANTES de compartir su ubicación (caso 593980787206).
func (c *Client) GetColorEquivalences() (Equivalencias, error) {
	var data Equivalencias
	res, err := c.get("/getColorEquivalences/")
	if err != nil {
		return data, err
	}
	if err := json.Unmarshal(res, &data); err != nil {
		return data, fmt.Errorf("respuesta de equivalencias no válida del backend: %w", err)
	}
	return data, nil
}

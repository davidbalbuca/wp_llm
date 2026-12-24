package main

// EL AGENTE DEL BACKEND HABLA POR EL BOT (24/12).
//
// Dueño: "openwa sigue escribiendo a los clientes que son del bot; debería escribir por el bot mismo; la idea es
// que el agente de IA tome control de los pedidos, sea autónomo y los salve". El agente (backend,
// core/fidelizacion) le escribía al cliente del bot desde el número de openwa: le llegaba un número que no conoce.
// Ahora le escribe por aquí (/internal/send-message con agente=true) y lo que el cliente conteste en las
// próximas horas se le pasa al backend (/georoutes/botAgente/), que lo atiende con la misma IA. El bot no
// contesta encima. Si el backend dice que ya no hay conversación del agente (terminó), el bot vuelve a atender
// ese mismo mensaje, como siempre.

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"wp-llm-gas/internal/config"
	"wp-llm-gas/internal/conversation"
)

// agenteHorasDefecto: cuánto queda el chat en manos del agente si el backend no lo dice.
const agenteHorasDefecto = 3

// clienteAgente es var para que los tests lo cambien.
var clienteAgente = &http.Client{Timeout: 10 * time.Second}

// dejarAlAgente anota lo que el agente le escribió (panel y memoria del modelo: si después el cliente le habla al
// bot, el bot sabe qué se le dijo) y deja el chat en sus manos. No toma el chat como una persona.
func dejarAlAgente(store conversation.Store, phone, texto string, horas float64) {
	if horas <= 0 {
		horas = agenteHorasDefecto
	}
	store.LogMessage(phone, "system", texto)
	store.AppendModel(phone, texto)
	store.SetAgenteHasta(phone, time.Now().Add(time.Duration(horas*float64(time.Hour))).Unix())
}

// pasarAlAgente le pasa al backend lo que escribió el cliente si el chat está en manos del agente. True si el
// agente lo atiende (el bot no contesta). Si el backend no lo atiende o no responde, el chat vuelve al bot.
func pasarAlAgente(cfg config.Config, store conversation.Store, phone, texto string) bool {
	if store.AgenteHasta(phone) <= time.Now().Unix() {
		return false
	}
	if atendido := preguntarAlAgente(cfg, phone, texto); atendido {
		store.AppendUser(phone, texto)
		log.Printf("[agente] %s: lo atiende el agente del backend", phone)
		return true
	}
	store.SetAgenteHasta(phone, 0)
	log.Printf("[agente] %s: el agente ya no lo atiende; vuelve al bot", phone)
	return false
}

func preguntarAlAgente(cfg config.Config, phone, texto string) bool {
	if cfg.BackendURL == "" || cfg.ChannelSecret == "" {
		return false
	}
	cuerpo, _ := json.Marshal(map[string]string{"phone": phone, "text": texto})
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(cfg.BackendURL, "/")+"/georoutes/botAgente/",
		bytes.NewReader(cuerpo))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Channel-Secret", cfg.ChannelSecret)
	resp, err := clienteAgente.Do(req)
	if err != nil {
		log.Printf("[agente] %s: el backend no respondió: %v", phone, err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Printf("[agente] %s: el backend respondió %d", phone, resp.StatusCode)
		return false
	}
	var r struct {
		Resultado struct {
			Atendido bool `json:"atendido"`
		} `json:"resultado"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return false
	}
	return r.Resultado.Atendido
}

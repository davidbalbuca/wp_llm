package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"wp-llm-gas/internal/config"
	"wp-llm-gas/internal/conversation"
)

// backendAgente simula /georoutes/botAgente/: responde atendido y anota lo que le llegó.
func backendAgente(t *testing.T, atendido bool, recibidos *[]map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/georoutes/botAgente/" || r.Header.Get("X-Channel-Secret") != "s" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		*recibidos = append(*recibidos, b)
		_ = json.NewEncoder(w).Encode(map[string]any{"resultado": map[string]any{"atendido": atendido}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLoQueContestaElClienteVaAlAgenteMientrasLoTiene(t *testing.T) {
	var recibidos []map[string]string
	srv := backendAgente(t, true, &recibidos)
	cfg := config.Config{BackendURL: srv.URL, ChannelSecret: "s"}
	store := conversation.NewMemStore()

	if pasarAlAgente(cfg, store, "593999", "hola") {
		t.Fatal("sin que el agente le haya escrito, el mensaje es del bot")
	}
	dejarAlAgente(store, "593999", "Hola Julio, ¿te lo mando?", 3)
	if !pasarAlAgente(cfg, store, "593999", "sí porfa") {
		t.Fatal("el agente le escribió: su respuesta tiene que ir al agente")
	}
	if len(recibidos) != 1 || recibidos[0]["phone"] != "593999" || recibidos[0]["text"] != "sí porfa" {
		t.Fatalf("al backend le llegó %v", recibidos)
	}
	// Y el bot sabe lo que se habló: si después le escriben a él, tiene el contexto.
	if h := store.History("593999"); len(h) != 2 {
		t.Fatalf("la memoria del modelo debería tener el mensaje del agente y la respuesta, tiene %d", len(h))
	}
}

func TestSiElAgenteYaTerminoElChatVuelveAlBot(t *testing.T) {
	var recibidos []map[string]string
	srv := backendAgente(t, false, &recibidos)
	cfg := config.Config{BackendURL: srv.URL, ChannelSecret: "s"}
	store := conversation.NewMemStore()
	dejarAlAgente(store, "593999", "¡Listo! Ya va en camino", 3)
	if pasarAlAgente(cfg, store, "593999", "gracias") {
		t.Fatal("el agente ya terminó: el mensaje es del bot")
	}
	if store.AgenteHasta("593999") != 0 {
		t.Fatal("el chat tiene que volver al bot")
	}
	pasarAlAgente(cfg, store, "593999", "otra cosa")
	if len(recibidos) != 1 {
		t.Fatalf("ya suelto, no se le vuelve a preguntar al backend (%d)", len(recibidos))
	}
}

func TestSiElBackendNoRespondeContestaElBot(t *testing.T) {
	cfg := config.Config{BackendURL: "http://127.0.0.1:1", ChannelSecret: "s"}
	store := conversation.NewMemStore()
	dejarAlAgente(store, "593999", "Hola", 3)
	if pasarAlAgente(cfg, store, "593999", "hola") {
		t.Fatal("sin backend, el cliente no se puede quedar sin respuesta")
	}
}

func TestLaManoDelAgenteVence(t *testing.T) {
	store := conversation.NewMemStore()
	store.SetAgenteHasta("593999", time.Now().Add(-time.Minute).Unix())
	if pasarAlAgente(config.Config{BackendURL: "http://x", ChannelSecret: "s"}, store, "593999", "hola") {
		t.Fatal("vencido el plazo, el chat es del bot")
	}
}

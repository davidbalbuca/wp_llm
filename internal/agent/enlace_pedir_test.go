package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
	"wp-llm-gas/internal/whatsapp"
)

func agenteConEnlace(t *testing.T, url string) (*Agent, conversation.Store, *[]string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "enlacePedidoWeb") && r.Header.Get("Authorization") == "Bearer jwt" {
			w.Write([]byte(`{"codigo":0,"mensaje":"OK","resultado":{"token":"x","vigencia_seg":7200,"url":"` + url + `"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	store := conversation.NewMemStore()
	ag := agentIncidente(nil, store)
	ag.gr = georoutes.NewClient(srv.URL)
	var enviados []string
	ag.enviarBoton = func(from, cuerpo, textoBoton, u string) error {
		enviados = append(enviados, cuerpo+"|"+textoBoton+"|"+u)
		return nil
	}
	return ag, store, &enviados
}

func TestPedirEnlaceContestaConBoton(t *testing.T) {
	const from = "593995041865"
	ag, store, enviados := agenteConEnlace(t, "https://ws11.geoware.lat/p/Ab3dEf9h0k2j/")
	store.SetAccount(from, conversation.Account{Username: "u", JWT: "jwt"})
	if !ag.ResponderPedirEnlace(from, "Quiero mi enlace para pedir gas") {
		t.Fatal("no contestó el mensaje del botón de la página")
	}
	if len(*enviados) != 1 || !strings.HasSuffix((*enviados)[0], "|"+BotonPedir+"|https://ws11.geoware.lat/p/Ab3dEf9h0k2j/") {
		t.Fatalf("botón enviado: %v", *enviados)
	}
}

func TestPedirEnlaceSinCuentaSigueAlModelo(t *testing.T) {
	ag, _, enviados := agenteConEnlace(t, "https://x/p/a/")
	if ag.ResponderPedirEnlace("593999000001", "quiero mi enlace para pedir gas") || len(*enviados) != 0 {
		t.Fatal("sin cuenta no hay enlace que dar: tiene que seguir al modelo")
	}
}

func TestOtroTextoNoEsPedirEnlace(t *testing.T) {
	for _, txt := range []string{"hola", "quiero gas", "el enlace no abre"} {
		if esPedirEnlace(txt) {
			t.Errorf("%q no es el mensaje del botón", txt)
		}
	}
	if !esPedirEnlace("¡Quiero mi enlace para pedir gas!") {
		t.Error("con signos también vale")
	}
}

func TestBotonEnlacePayload(t *testing.T) {
	p := whatsapp.BotonEnlacePayload("593", "texto", "🛒 Pedir gas aquí, ahora mismo", "https://x/p/a/")
	in := p["interactive"].(map[string]any)
	params := in["action"].(map[string]any)["parameters"].(map[string]string)
	if in["type"] != "cta_url" || params["url"] != "https://x/p/a/" || len([]rune(params["display_text"])) > 20 {
		t.Fatalf("payload: %+v", p)
	}
}

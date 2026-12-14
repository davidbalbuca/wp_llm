package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"wp-llm-gas/internal/catalog"
	"wp-llm-gas/internal/config"
	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
)

// William Azas, 14/12: dos "Casa" (Hermano Miguel y el pin por defecto del centro). Mandó su ubicación de Hermano
// Miguel y los pedidos #1482 y #1484 fueron al centro. Ver casasrepetidas.go.

const casasDeWilliam = `[
	{"id":1014,"alias":"Casa","direccion":"Dirección no disponible","latitude":-2.9005498,"longitude":-79.0045297},
	{"id":1050,"alias":"Casa","direccion":"Coronel C. Monsalve, Hermano Miguel, Cuenca","latitude":-2.8761453,"longitude":-78.9845597},
	{"id":7,"alias":"WhatsApp","direccion":"x","latitude":-2.95,"longitude":-79.05}
]`

const ubicacionDeWilliamLat, ubicacionDeWilliamLng = -2.876346, -78.984856

type backendCasas struct {
	mu       sync.Mutex
	dirs     string
	borradas []int
	pedidos  []map[string]any
	creadas  []map[string]any
	srv      *httptest.Server
}

func nuevoBackendCasas(t *testing.T, dirs string) *backendCasas {
	t.Helper()
	b := &backendCasas{dirs: dirs}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cuerpo, _ := io.ReadAll(r.Body)
		var m map[string]any
		json.Unmarshal(cuerpo, &m)
		b.mu.Lock()
		defer b.mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "login"):
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":{"access":"jwt","refresh":"r"}}`))
		case strings.Contains(r.URL.Path, "getDirectionsClient"):
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":` + b.dirs + `}`))
		case strings.Contains(r.URL.Path, "deleteDirectionClient"):
			if r.Method != http.MethodPatch {
				w.WriteHeader(http.StatusMethodNotAllowed)
				w.Write([]byte(`{"codigo":-1,"mensaje":"metodo"}`))
				return
			}
			b.borradas = append(b.borradas, int(m["id"].(float64)))
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":null}`))
		case strings.Contains(r.URL.Path, "createDirectionClient"):
			b.creadas = append(b.creadas, m)
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":{"id":9}}`))
		case strings.Contains(r.URL.Path, "wppOrder"):
			b.pedidos = append(b.pedidos, m)
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":{"idpedido":1485,"conductorasignado":"Jonathan"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *backendCasas) agente(t *testing.T, from string, conPedido bool) (*Agent, conversation.Store, *[]string) {
	t.Helper()
	store := conversation.NewMemStore()
	store.SetProfile(from, conversation.Profile{Identificacion: "0105566777", Nombres: "William Azas"})
	store.SetAccount(from, conversation.Account{Username: "u", Password: "p", JWT: "jwt"})
	if conPedido {
		store.SetPedidoEnCurso(from, conversation.PedidoEnCurso{Color: "BLANCO", Cantidad: 2,
			Flujo: conversation.FlujoInmediato})
	}
	ag := agentDePrueba(nil, store)
	ag.catalog = catalog.NewStaticForTest(&catalog.Context{
		Products: []georoutes.Product{{IDProducto: 1, IDCategoria: 1, Nombre: "GAS 15KG",
			Colores: []georoutes.Color{{ID: 1, Nombre: "BLANCO"}}}},
		Payments: []georoutes.Payment{{ID: 1, Nombre: "Efectivo"}},
	})
	ag.gr = georoutes.NewClient(b.srv.URL)
	ag.cfg = config.Config{BotHorarioInicio: "00:00", BotHorarioFin: "23:59"}
	var menus []string
	ag.enviarMenu = func(_, cuerpo string, opciones []string) error {
		menus = append(menus, cuerpo+" ["+strings.Join(opciones, "|")+"]")
		return nil
	}
	return ag, store, &menus
}

// INCIDENTE 14/12 — manda la ubicación de una de sus dos Casa: va a ESA, se quita la otra y se le dice.
func TestIncidenteWilliam_LaUbicacionDecideCualCasaYSeQuitaLaOtra(t *testing.T) {
	const from = "593967574164"
	b := nuevoBackendCasas(t, casasDeWilliam)
	ag, _, _ := b.agente(t, from, false)

	alias, calle := ag.destinoDelPedido(from, "jwt", ubicacionDeWilliamLat, ubicacionDeWilliamLng)
	if alias != "Casa" || !strings.Contains(calle, "Monsalve") {
		t.Fatalf("destino = %q / %q; debía ser la Casa de Hermano Miguel", alias, calle)
	}
	if len(b.borradas) != 1 || b.borradas[0] != 1014 {
		t.Fatalf("borradas = %v; debía quitarse solo la Casa del centro (1014)", b.borradas)
	}
	aviso := ag.conAvisoDeCasas(from, "Tu pedido va en camino")
	for _, debe := range []string{"2 direcciones guardadas como *Casa*", "Monsalve", "sin calle registrada",
		"Tu pedido va en camino"} {
		if !strings.Contains(aviso, debe) {
			t.Errorf("al cliente no se le dice %q: %q", debe, aviso)
		}
	}
	if otra := ag.conAvisoDeCasas(from, "gracias"); otra != "gracias" {
		t.Errorf("el aviso se repitió: %q", otra)
	}
}

// Dos "Casa" en el mismo sitio (la guardó dos veces) no confunden a nadie: no se toca nada.
func TestDosCasasEnElMismoSitioNoSeTocan(t *testing.T) {
	const from = "593967574165"
	b := nuevoBackendCasas(t, `[
		{"id":1,"alias":"Casa","direccion":"Av. Solano 1","latitude":-2.876346,"longitude":-78.984856},
		{"id":2,"alias":"Casa","direccion":"Av. Solano 1","latitude":-2.876400,"longitude":-78.984900}]`)
	ag, _, _ := b.agente(t, from, false)
	ag.destinoDelPedido(from, "jwt", ubicacionDeWilliamLat, ubicacionDeWilliamLng)
	if len(b.borradas) != 0 {
		t.Errorf("se borró %v sin que hubiera confusión posible", b.borradas)
	}
}

// Escribe "Casa" (sin mandar la ubicación) y tiene dos: se le pregunta a cuál, con la calle de cada una; no se
// elige por él. Con su respuesta, el pedido va a esa y se quita la otra.
func TestNombraCasaYTieneDos_SeLePreguntaACual(t *testing.T) {
	const from = "593967574166"
	b := nuevoBackendCasas(t, casasDeWilliam)
	ag, store, menus := b.agente(t, from, true)

	reply, manejado := ag.ResponderDireccionGuardada(from, "a la casa")
	if !manejado || reply != "" {
		t.Fatalf("manejado=%v reply=%q; debía mandarse el menú", manejado, reply)
	}
	if len(b.pedidos) != 0 {
		t.Fatalf("se registró un pedido sin saber a cuál Casa: %v", b.pedidos)
	}
	if len(*menus) != 1 || !strings.Contains((*menus)[0], "Casa 1") || !strings.Contains((*menus)[0], "Casa 2") ||
		!strings.Contains((*menus)[0], "Monsalve") || !strings.Contains((*menus)[0], "sin calle registrada") {
		t.Fatalf("menú = %v", *menus)
	}

	reply, manejado = ag.ResponderDireccionGuardada(from, "Casa 2")
	if !manejado {
		t.Fatal("la elección no se resolvió en código")
	}
	if len(b.pedidos) != 1 {
		t.Fatalf("pedidos = %d; debía registrarse uno", len(b.pedidos))
	}
	loc, _ := store.GetLocation(from)
	if loc.Latitude != -2.8761453 {
		t.Errorf("el pedido no va a la Casa 2 (Hermano Miguel): %+v", loc)
	}
	if len(b.borradas) != 1 || b.borradas[0] != 1014 {
		t.Errorf("borradas = %v; debía quitarse la del centro", b.borradas)
	}
	if !strings.Contains(reply, "Tenías 2 direcciones") {
		t.Errorf("no se le contó lo de sus dos Casa: %q", reply)
	}
}

// Con una sola "Casa" todo sigue como antes: se registra directo.
func TestConUnaSolaCasaNoSePregunta(t *testing.T) {
	const from = "593967574167"
	b := nuevoBackendCasas(t, `[{"id":1050,"alias":"Casa","direccion":"Coronel C. Monsalve","latitude":-2.8761453,"longitude":-78.9845597}]`)
	ag, _, menus := b.agente(t, from, true)
	if _, manejado := ag.ResponderDireccionGuardada(from, "Casa"); !manejado {
		t.Fatal("no se resolvió")
	}
	if len(*menus) != 0 || len(b.pedidos) != 1 || len(b.borradas) != 0 {
		t.Errorf("menús=%v pedidos=%d borradas=%v", *menus, len(b.pedidos), b.borradas)
	}
}

// Guarda una ubicación como "Casa" y ya tenía otra "Casa" en otro sitio: la nueva reemplaza a la vieja.
func TestGuardarCasaNuevaReemplazaLaVieja(t *testing.T) {
	const from = "593967574168"
	b := nuevoBackendCasas(t, `[{"id":1014,"alias":"Casa","direccion":"Dirección no disponible","latitude":-2.9005498,"longitude":-79.0045297}]`)
	ag, store, _ := b.agente(t, from, false)
	store.SetPendingGuardarUbicacion(from, conversation.PendingGuardarUbicacion{
		Latitude: ubicacionDeWilliamLat, Longitude: ubicacionDeWilliamLng})

	reply, manejado := ag.ResponderGuardarUbicacion(from, BotonGuardarCasa)
	if !manejado {
		t.Fatal("no se resolvió el menú de guardar")
	}
	if len(b.creadas) != 1 || len(b.borradas) != 1 || b.borradas[0] != 1014 {
		t.Fatalf("creadas=%v borradas=%v", b.creadas, b.borradas)
	}
	if !strings.Contains(reply, "la reemplacé") {
		t.Errorf("no se le dijo que reemplazó la vieja: %q", reply)
	}
}

// El prompt ofrece cada nombre una vez: dos botones "Casa" iguales no se pueden distinguir.
func TestElPromptNoRepiteNombres(t *testing.T) {
	const from = "593967574169"
	b := nuevoBackendCasas(t, casasDeWilliam)
	ag, _, _ := b.agente(t, from, true)
	_, p := ag.construirSistema(from)
	if !strings.Contains(p, "DIRECCIONES GUARDADAS") || strings.Contains(p, `"Casa", "Casa"`) {
		t.Errorf("el prompt repite el nombre: %s", p)
	}
}

package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
)

// 08/12, Alonso (búsqueda 1065): pidió AMARILLO, había un repartidor con BLANCO a 6 min y el bot
// solo le preguntó "¿deseas esperar?". Dos huecos: el bot leía solo la lista "nadie tiene tu color"
// (y había un amarillo en la zona que no contestaba), y en SIN_CONDUCTOR solo se ofrecía el color
// del camión de respaldo. Una persona del equipo tuvo que escribirle a mano para ofrecerle blanco.

type backendMasRapido struct {
	mu         sync.Mutex
	resultado  string // el "resultado" de checkColorAlternatives
	auth       []string
	decisiones []bool
	servidor   *httptest.Server
}

func nuevoBackendMasRapido(t *testing.T, resultado string) *backendMasRapido {
	t.Helper()
	b := &backendMasRapido{resultado: resultado}
	b.servidor = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "checkColorAlternatives"):
			b.auth = append(b.auth, r.Header.Get("Authorization"))
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":` + b.resultado + `}`))
		case strings.Contains(r.URL.Path, "login"):
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":{"access":"jwt","refresh":"r"}}`))
		case strings.Contains(r.URL.Path, "decisionBusquedaConductor"):
			var cuerpo struct {
				Esperar bool `json:"esperar"`
			}
			datos, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(datos, &cuerpo)
			b.decisiones = append(b.decisiones, cuerpo.Esperar)
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":{"estado":"ESPERANDO"}}`))
		default:
			w.Write([]byte(`{"codigo":0,"mensaje":"ok","resultado":{}}`))
		}
	}))
	t.Cleanup(b.servidor.Close)
	return b
}

const blancoMasRapido = `{"alternativas":[],"mas_rapido":{"idcolor":1,"color":"BLANCO","conductores":1,"minutos":6,"minutos_tu_color":4}}`

func agenteEsperandoAmarilloCon(t *testing.T, b *backendMasRapido, from string) (*Agent, conversation.Store, *[]string) {
	t.Helper()
	store := conversation.NewMemStore()
	store.SetPendingWait(from, conversation.PendingWait{
		IDCategoria: 2, IDProducto: 1, IDColor: 2, Cantidad: 1, IDTipoPago: 1,
		ProductoNombre: "GAS 15KG", ColorNombre: "AMARILLO", IDBusqueda: 1065,
	})
	store.SetAccount(from, conversation.Account{Username: "u", Password: "p"})
	ag := agentDePrueba(nil, store)
	ag.gr = georoutes.NewClient(b.servidor.URL)
	var menus []string
	ag.enviarMenu = func(_, cuerpo string, opciones []string) error {
		menus = append(menus, cuerpo+" ["+strings.Join(opciones, " / ")+"]")
		return nil
	}
	return ag, store, &menus
}

// Hay amarillo en la zona pero nadie lo tomó, y un blanco se lo puede llevar: se le ofrece.
func TestIncidente_AlonsoSeLeOfreceElBlancoAunqueHayaAmarilloQueNoContesta(t *testing.T) {
	const from = "593999010651"
	b := nuevoBackendMasRapido(t, blancoMasRapido)
	ag, store, menus := agenteEsperandoAmarilloCon(t, b, from)

	ag.revisarColorAlternoEnEspera(from, "jwt-del-cliente", -2.9, -79.0, time.Now())

	if len(*menus) != 1 {
		t.Fatalf("se esperaba UNA oferta de blanco, salieron %d", len(*menus))
	}
	m := (*menus)[0]
	for _, debe := range []string{"AMARILLO", "BLANCO", "6 min", "mismo precio", "Sí, blanco", BotonSeguirEsperando} {
		if !strings.Contains(m, debe) {
			t.Errorf("la oferta no dice %q: %q", debe, m)
		}
	}
	if strings.Contains(m, "camión") {
		t.Errorf("no es el camión de Ubi, es un repartidor cualquiera: %q", m)
	}
	if len(b.auth) != 1 || b.auth[0] != "Bearer jwt-del-cliente" {
		t.Errorf("el bot tiene que preguntar CON el jwt del cliente (así el backend ve su búsqueda): %v", b.auth)
	}
	if sw, hay := store.GetPendingColorSwap(from); !hay || sw.ColorAlterno != "BLANCO" || sw.IDColorAlterno != 1 || sw.SinConductor {
		t.Errorf("la oferta no quedó pendiente bien: %+v", sw)
	}
}

// Venció la búsqueda inicial: ANTES del "¿deseas esperar?" se le ofrece el blanco. Si dice "espero
// el mío", se acepta la espera en el backend (si no, la búsqueda se cerraría sola).
func TestIncidente_AlonsoAlVencerLaBusquedaVaElBlancoAntesDeEsperar(t *testing.T) {
	const from = "593999010652"
	b := nuevoBackendMasRapido(t, blancoMasRapido)
	ag, store, menus := agenteEsperandoAmarilloCon(t, b, from)

	if !ag.ofrecerColorAlVencerLaBusqueda(from, "jwt", 1065, -2.9, -79.0) {
		t.Fatal("al vencer la búsqueda no se ofreció el blanco")
	}
	if len(*menus) != 1 || !strings.Contains((*menus)[0], "BLANCO") {
		t.Fatalf("no salió la oferta de blanco: %v", *menus)
	}
	// La siguiente vuelta (7 s después) no le repite nada ni le manda el menú de esperar encima.
	if !ag.ofrecerColorAlVencerLaBusqueda(from, "jwt", 1065, -2.9, -79.0) || len(*menus) != 1 {
		t.Fatalf("en la siguiente vuelta se le repitió o se soltó la oferta: %v", *menus)
	}

	reply, manejado := ag.ResponderCambioColor(from, BotonSeguirEsperando)
	if !manejado || !strings.Contains(strings.ToLower(reply), "amarillo") {
		t.Fatalf("\"espero el mío\" no se resolvió: %q %v", reply, manejado)
	}
	if len(b.decisiones) != 1 || !b.decisiones[0] {
		t.Errorf("no se aceptó la espera en el backend: %v", b.decisiones)
	}
	if _, sigue := store.GetPendingWait(from); !sigue {
		t.Error("se cerró la espera de un cliente que sigue esperando su amarillo")
	}
}

// Sin equivalente al vencer: sigue el "¿deseas esperar?" de siempre.
func TestAlVencerSinEquivalenteVaElMenuDeEsperar(t *testing.T) {
	const from = "593999010653"
	b := nuevoBackendMasRapido(t, `{"alternativas":[],"mas_rapido":null}`)
	ag, _, menus := agenteEsperandoAmarilloCon(t, b, from)
	if ag.ofrecerColorAlVencerLaBusqueda(from, "jwt", 1065, -2.9, -79.0) {
		t.Fatal("sin equivalente dijo que había oferta: el cliente se quedaría sin el menú de esperar")
	}
	if len(*menus) != 0 {
		t.Errorf("salió un menú sin haber nada que ofrecer: %v", *menus)
	}
}

// Se le ofreció mientras buscaba y no contestó; al vencer, su "espero el mío" también acepta la
// espera en el backend, y no se le encima el menú de esperar.
func TestOfertaSinContestarAlVencerSeVuelveDeSinConductor(t *testing.T) {
	const from = "593999010654"
	b := nuevoBackendMasRapido(t, blancoMasRapido)
	ag, store, menus := agenteEsperandoAmarilloCon(t, b, from)
	ag.revisarColorAlternoEnEspera(from, "jwt", -2.9, -79.0, time.Now())

	if !ag.ofrecerColorAlVencerLaBusqueda(from, "jwt", 1065, -2.9, -79.0) {
		t.Fatal("con la oferta sin contestar se le mandaría el menú de esperar encima")
	}
	if len(*menus) != 1 {
		t.Errorf("se le repitió la oferta: %v", *menus)
	}
	if sw, _ := store.GetPendingColorSwap(from); !sw.SinConductor {
		t.Error("la oferta no quedó marcada como de SIN_CONDUCTOR")
	}
	ag.ResponderCambioColor(from, "no")
	if len(b.decisiones) != 1 || !b.decisiones[0] {
		t.Errorf("no se aceptó la espera en el backend: %v", b.decisiones)
	}
}

func TestTextoColorMasRapidoSinMinutos(t *testing.T) {
	texto := TextoColorMasRapido("TOMATE", georoutes.AlternativaColor{Color: "BLANCO"})
	if !strings.Contains(texto, "TOMATE") || !strings.Contains(texto, "BLANCO cerca") || strings.Contains(texto, "min") {
		t.Errorf("texto raro sin minutos: %q", texto)
	}
}

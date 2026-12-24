package conversation

import (
	"path/filepath"
	"testing"
)

// El chat en manos del agente del backend (24/12) sobrevive a un reinicio del bot: un despliegue a mitad de un
// rescate no puede hacer que la respuesta del cliente la conteste el bot.
func TestAgenteHastaSobreviveAlReinicio(t *testing.T) {
	ruta := filepath.Join(t.TempDir(), "bot.db")
	s, err := NewSQLiteStore(ruta, 30)
	if err != nil {
		t.Fatal(err)
	}
	if s.AgenteHasta("593999") != 0 {
		t.Fatal("sin marcar, 0")
	}
	s.SetAgenteHasta("593999", 1767000000)
	otra, err := NewSQLiteStore(ruta, 30)
	if err != nil {
		t.Fatal(err)
	}
	if got := otra.AgenteHasta("593999"); got != 1767000000 {
		t.Fatalf("después de reiniciar: %d", got)
	}
	otra.SetAgenteHasta("593999", 0)
	if otra.AgenteHasta("593999") != 0 {
		t.Fatal("soltar lo deja en 0")
	}
}

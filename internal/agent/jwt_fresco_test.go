package agent

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wp-llm-gas/internal/conversation"
	"wp-llm-gas/internal/georoutes"
)

// jwtDePrueba arma un JWT (firma de mentira) que vence en ese momento.
func jwtDePrueba(vence time.Time) string {
	cab := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	cuerpo := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d,"user_id":19}`, vence.Unix())))
	return cab + "." + cuerpo + ".firma"
}

// backendConLogin: /login/ da un JWT nuevo; enlacePedidoWeb solo responde si llega ESE JWT o uno vigente dado.
func backendConLogin(t *testing.T, vigente string) (*Agent, conversation.Store, *int, *[]string) {
	t.Helper()
	nuevo := jwtDePrueba(time.Now().Add(7 * 24 * time.Hour))
	logins := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/login/"):
			logins++
			w.Write([]byte(`{"codigo":0,"mensaje":"OK","resultado":{"access":"` + nuevo + `","refresh":"r"}}`))
		case strings.Contains(r.URL.Path, "enlacePedidoWeb"):
			auth := r.Header.Get("Authorization")
			if auth != "Bearer "+nuevo && auth != "Bearer "+vigente {
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"detail":"Given token not valid for any token type"}`))
				return
			}
			w.Write([]byte(`{"codigo":0,"mensaje":"OK","resultado":{"url":"https://pedidos.ubi.ec/p/Ab3dEf9h0k2j/"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	store := conversation.NewMemStore()
	ag := agentIncidente(nil, store)
	ag.gr = georoutes.NewClient(srv.URL)
	var enviados []string
	ag.enviarBoton = func(from, cuerpo, textoBoton, u string) error {
		enviados = append(enviados, u)
		return nil
	}
	return ag, store, &logins, &enviados
}

// Caso del dueño, 24/12: volvió tras 2 meses, el JWT guardado había vencido y el backend dio 401: sin botón.
func TestEnlaceConJWTVencidoRenuevaYMandaElBoton(t *testing.T) {
	const from = "593995041865"
	ag, store, logins, enviados := backendConLogin(t, "")
	viejo := jwtDePrueba(time.Now().Add(-1400 * time.Hour))
	store.SetAccount(from, conversation.Account{Username: "wa593995041865", Password: "p", JWT: viejo})
	if !ag.ResponderPedirEnlace(from, "Quiero mi enlace para pedir gas") {
		t.Fatal("con el JWT vencido tenía que renovarlo y mandar el botón")
	}
	if *logins != 1 || len(*enviados) != 1 {
		t.Fatalf("logins=%d enviados=%v", *logins, *enviados)
	}
	if acc, _ := store.GetAccount(from); acc.JWT == viejo {
		t.Fatal("el JWT renovado no quedó guardado")
	}
}

func TestEnlaceConJWTVigenteNoHaceLogin(t *testing.T) {
	const from = "593995041865"
	vigente := jwtDePrueba(time.Now().Add(3 * 24 * time.Hour))
	ag, store, logins, enviados := backendConLogin(t, vigente)
	store.SetAccount(from, conversation.Account{Username: "u", Password: "p", JWT: vigente})
	if !ag.ResponderPedirEnlace(from, "Quiero mi enlace para pedir gas") || *logins != 0 || len(*enviados) != 1 {
		t.Fatalf("logins=%d enviados=%v", *logins, *enviados)
	}
}

func TestJWTIlegibleSeUsaComoAntes(t *testing.T) {
	ag, store, logins, _ := backendConLogin(t, "")
	store.SetAccount("593", conversation.Account{Username: "u", Password: "p", JWT: "jwt"})
	if jwt, ok := ag.jwtVigente("593"); !ok || jwt != "jwt" || *logins != 0 {
		t.Fatalf("ok=%v logins=%d", ok, *logins)
	}
}

func TestSinJWTGuardadoNoInventaCuenta(t *testing.T) {
	ag, store, logins, _ := backendConLogin(t, "")
	store.SetAccount("593", conversation.Account{Username: "u", Password: "p"})
	if _, ok := ag.jwtVigente("593"); ok || *logins != 0 {
		t.Fatal("cliente que nunca pidió (sin JWT): igual que antes, nada")
	}
}

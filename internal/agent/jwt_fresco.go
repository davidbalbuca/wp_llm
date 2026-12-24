package agent

// EL JWT DEL CLIENTE, VIGENTE (24/12).
//
// El JWT guardado en la cuenta dura 7 días (ACCESS_TOKEN_LIFETIME del backend). Los caminos del pedido hacen login
// cada vez, pero las direcciones guardadas ("Casa"), guardar una ubicación y el enlace para pedir usaban el JWT
// guardado tal cual: con un cliente que volvía después de una semana el backend respondía 401 y se caían en
// silencio (el dueño, 24/12: tocó "Pedir mi enlace por WhatsApp" tras 2 meses y no le salió el botón).
// jwtVigente devuelve el guardado si todavía sirve y, si no, hace login y lo guarda.

import (
	"encoding/base64"
	"encoding/json"
	"log"
	"strings"
	"time"
)

// margenJWT: un JWT que vence dentro de este margen ya se renueva (que no muera a mitad de la llamada).
const margenJWT = 2 * time.Minute

// jwtVence lee el "exp" del JWT sin verificar la firma (eso lo hace el backend). False si no se puede leer.
func jwtVence(jwt string) (time.Time, bool) {
	partes := strings.Split(jwt, ".")
	if len(partes) != 3 {
		return time.Time{}, false
	}
	crudo, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(partes[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if json.Unmarshal(crudo, &claims) != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(claims.Exp), 0), true
}

// jwtVigente devuelve un JWT que sirve para el cliente de ese número. Como antes, sin cuenta o sin JWT guardado
// (cliente que nunca pidió) devuelve false. Si el guardado venció, hace login con la cuenta
// del bot y guarda el nuevo; si el login falla, false.
func (a *Agent) jwtVigente(from string) (string, bool) {
	account, hay := a.store.GetAccount(from)
	if !hay || account.JWT == "" {
		return "", false
	}
	// Solo se renueva si se sabe que vence: uno ilegible se usa como antes (el backend dirá).
	if vence, ok := jwtVence(account.JWT); !ok || time.Until(vence) > margenJWT {
		return account.JWT, true
	}
	if account.Username == "" {
		return "", false
	}
	tokens, err := a.gr.Login(account.Username, account.Password)
	if err != nil || tokens.Access == "" {
		log.Printf("[jwt] %s: el JWT guardado venció y el login falló: %v", from, err)
		return "", false
	}
	account.JWT = tokens.Access
	account.Refresh = tokens.Refresh
	a.store.SetAccount(from, account)
	log.Printf("[jwt] %s: JWT renovado (el guardado había vencido)", from)
	return tokens.Access, true
}

package relay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// En-têtes signés, dans les deux sens (boutique → relais et relais → boutique).
const (
	HeaderShop      = "X-SH-Shop"
	HeaderTimestamp = "X-SH-Timestamp"
	HeaderNonce     = "X-SH-Nonce"
	HeaderSignature = "X-SH-Signature"
)

// Signature calcule la signature d'une demande : HMAC-SHA256 en hexadécimal minuscule de
// « horodatage\nnonce\nVERBE\nchemin\nSHA-256 du corps ». Le chemin contient les paramètres d'adresse.
func Signature(secret, timestamp, nonce, verb, path string, body []byte) string {
	h := sha256.Sum256(body)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(timestamp + "\n" + nonce + "\n" + strings.ToUpper(verb) + "\n" + path + "\n" + hex.EncodeToString(h[:])))
	return hex.EncodeToString(m.Sum(nil))
}

const clockSkew = 5 * time.Minute

var (
	nonceRe = regexp.MustCompile(`^[A-Za-z0-9_\-]{16,64}$`)
	keyRe   = regexp.MustCompile(`^[A-Za-z0-9_\-]{8,64}$`)
)

// Authenticate reconnaît la boutique qui a signé une demande.
func (s *Service) Authenticate(key, timestamp, nonce, signature, verb, path string, body []byte) (*Shop, *Error) {
	denied := fail(401, "bad_signature", "Signature refusée : vérifiez le code de liaison dans Encaisse.")
	if !keyRe.MatchString(key) || !nonceRe.MatchString(nonce) || len(signature) != 64 {
		return nil, denied
	}
	at, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return nil, denied
	}
	shop, err := loadShop(s.DB, "key_id = ?", key)
	if err != nil {
		return nil, s.internal(err)
	}
	secret := ""
	if shop != nil {
		if secret, err = s.Vault.Open(label("shop", shop.ID), shop.keySecret); err != nil {
			return nil, s.internal(err)
		}
	}
	want := Signature(secret, timestamp, nonce, verb, path, body)
	if !hmac.Equal([]byte(want), []byte(strings.ToLower(signature))) || shop == nil || secret == "" {
		return nil, denied
	}
	now := s.Now()
	if d := now.Sub(time.Unix(at, 0)); d > clockSkew || d < -clockSkew {
		return nil, fail(401, "clock_skew", "Horodatage trop éloigné de l'heure du relais (5 minutes au plus). Vérifiez l'heure du serveur de la boutique.")
	}
	res, err := s.DB.Exec("INSERT OR IGNORE INTO nonces(key_id, nonce, at) VALUES(?,?,?)", key, nonce, now.Unix())
	if err != nil {
		return nil, s.internal(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fail(401, "replayed", "Demande déjà reçue (nonce réutilisé).")
	}
	return shop, nil
}

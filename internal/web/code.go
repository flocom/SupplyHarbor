package web

import (
	"crypto/rand"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/vault"
)

// Usages d'un code à usage unique.
const (
	CodeInstall  = "installation"
	CodePassword = "mot_de_passe"
)

const (
	codeTries    = 5
	codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 32 signes, sans I, O, 0 ni 1
)

// NewCode crée un code à usage unique et remplace le précédent. Seule son empreinte est gardée.
func NewCode(db *store.DB, v *vault.Vault, usage string, now time.Time, life time.Duration) (string, error) {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	var b strings.Builder
	for i, c := range raw {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(codeAlphabet[int(c)%len(codeAlphabet)])
	}
	code := b.String()
	err := db.Tx(func(tx *sql.Tx) error {
		for k, val := range map[string]string{
			"code_hash": v.MAC("code", []byte(plainCode(code))), "code_usage": usage, "code_essais": "",
			"code_fin": strconv.FormatInt(now.Add(life).Unix(), 10),
		} {
			if err := store.SetSetting(tx, k, val); err != nil {
				return err
			}
		}
		return nil
	})
	return code, err
}

func plainCode(s string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(codeAlphabet, r) {
			return r
		}
		return -1
	}, strings.ToUpper(s))
}

// Réponses de useCode.
type codeResult int

const (
	codeWrong     codeResult = iota
	codeOK                   // accepté, et effacé : il ne resservira pas
	codeExhausted            // cinquième essai raté : le code est effacé
	codeNone                 // aucun code valable (expiré, déjà utilisé, jamais créé)
)

// useCode vérifie un code. L'essai est compté avant la comparaison, dans la même transaction.
func (s *Server) useCode(usage, text string) (res codeResult, err error) {
	err = s.DB.Tx(func(tx *sql.Tx) error {
		hash := store.Setting(tx, "code_hash")
		end, _ := strconv.ParseInt(store.Setting(tx, "code_fin"), 10, 64)
		if hash == "" || store.Setting(tx, "code_usage") != usage || s.Now().Unix() > end {
			res = codeNone
			return nil
		}
		tries, _ := strconv.Atoi(store.Setting(tx, "code_essais"))
		tries++
		switch {
		case equal(s.Vault.MAC("code", []byte(plainCode(text))), hash):
			res = codeOK
		case tries >= codeTries:
			res = codeExhausted
		default:
			res = codeWrong
			return store.SetSetting(tx, "code_essais", strconv.Itoa(tries))
		}
		return store.SetSetting(tx, "code_hash", "")
	})
	return res, err
}

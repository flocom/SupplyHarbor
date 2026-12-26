package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
)

// Alert est un message pour l'administrateur.
type Alert struct {
	ID        int64
	Text      string
	CreatedAt int64
	SentAt    int64
	ClosedAt  int64
}

// Alert enregistre une alerte une seule fois par clé, puis l'envoie si Telegram est réglé.
// Le texte ne contient jamais de secret ni de donnée client.
func (s *Service) Alert(key, text string) {
	res, err := s.DB.Exec("INSERT OR IGNORE INTO alerts(key, text, created_at) VALUES(?,?,?)", key, text, s.Now().Unix())
	if err != nil {
		s.Log.Error("alerte", "erreur", err.Error())
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.Log.Warn("alerte", "cle", key)
		s.wake()
	}
}

// closeAlerts ferme les alertes dont la clé commence par prefix.
func (s *Service) closeAlerts(prefix string) {
	_, err := s.DB.Exec("UPDATE alerts SET closed_at = ? WHERE closed_at = 0 AND substr(key, 1, ?) = ?", s.Now().Unix(), len(prefix), prefix)
	if err != nil {
		s.Log.Error("alerte", "erreur", err.Error())
	}
}

// CloseAlert ferme une alerte à la main ; 0 les ferme toutes.
func (s *Service) CloseAlert(id int64) error {
	_, err := s.DB.Exec("UPDATE alerts SET closed_at = ? WHERE closed_at = 0 AND (? = 0 OR id = ?)", s.Now().Unix(), id, id)
	return err
}

// Alerts liste les alertes ouvertes, la plus récente d'abord.
func (s *Service) Alerts(limit int) ([]Alert, error) {
	rows, err := s.DB.Query("SELECT id, text, created_at, sent_at, closed_at FROM alerts WHERE closed_at = 0 ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Alert
	for rows.Next() {
		var a Alert
		if err := rows.Scan(&a.ID, &a.Text, &a.CreatedAt, &a.SentAt, &a.ClosedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

var (
	botToken = regexp.MustCompile(`^[0-9]{5,20}:[A-Za-z0-9_\-]{20,100}$`)
	botChat  = regexp.MustCompile(`^(-?[0-9]{3,20}|@[A-Za-z0-9_]{4,40})$`)
)

// SetTelegram règle le robot. Deux champs vides : alertes Telegram coupées. Un jeton vide garde l'ancien.
func (s *Service) SetTelegram(token, chat string) error {
	if token == "" && chat == "" {
		if err := store.SetSetting(s.DB, "telegram_jeton", ""); err != nil {
			return err
		}
		return store.SetSetting(s.DB, "telegram_destinataire", "")
	}
	if !botChat.MatchString(chat) {
		return errors.New("destinataire Telegram invalide : un numéro (parfois précédé de -) ou @nom")
	}
	if token == "" {
		if store.Setting(s.DB, "telegram_jeton") == "" {
			return errors.New("le jeton du robot Telegram est obligatoire")
		}
	} else {
		if !botToken.MatchString(token) {
			return errors.New("jeton de robot Telegram invalide : il ressemble à 123456789:ABC…")
		}
		if err := store.SetSetting(s.DB, "telegram_jeton", s.Vault.Seal("telegram", token)); err != nil {
			return err
		}
	}
	if err := store.SetSetting(s.DB, "telegram_destinataire", chat); err != nil {
		return err
	}
	// Les alertes déjà lues dans l'administration ne partent pas d'un coup.
	_, err := s.DB.Exec("UPDATE alerts SET sent_at = ? WHERE sent_at = 0", s.Now().Unix())
	return err
}

// Telegram dit si les alertes Telegram sont réglées, et pour quel destinataire.
func (s *Service) Telegram() (chat string, on bool) {
	chat = store.Setting(s.DB, "telegram_destinataire")
	return chat, chat != "" && store.Setting(s.DB, "telegram_jeton") != ""
}

// SendTelegram envoie un message. Seul sendMessage est utilisé : jamais setWebhook ni getUpdates,
// car le robot sert peut-être déjà à une boutique. Aucune erreur ne cite l'adresse, qui contient le jeton.
func (s *Service) SendTelegram(ctx context.Context, text string) error {
	chat, on := s.Telegram()
	if !on {
		return errors.New("Telegram n'est pas réglé")
	}
	token, err := s.Vault.Open("telegram", store.Setting(s.DB, "telegram_jeton"))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	body := supplier.Encode(map[string]any{"chat_id": chat, "text": "SupplyHarbor : " + text, "disable_web_page_preview": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.TelegramBase+"/bot"+token+"/sendMessage", bytes.NewReader(body))
	if err != nil {
		return errors.New("envoi Telegram impossible")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.hooks.Do(req)
	if err != nil {
		return errors.New("Telegram ne répond pas")
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	switch res.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusNotFound:
		return errors.New("Telegram refuse le jeton du robot")
	case http.StatusBadRequest, http.StatusForbidden:
		return errors.New("Telegram refuse ce destinataire : écrivez d'abord un message au robot")
	}
	return errors.New("Telegram a répondu « HTTP " + itoa(int64(res.StatusCode)) + " »")
}

func (s *Service) sendAlerts(ctx context.Context) {
	if _, on := s.Telegram(); !on {
		return
	}
	now := s.Now().Unix()
	rows, err := s.DB.Query("SELECT id, text FROM alerts WHERE sent_at = 0 AND closed_at = 0 AND tries < 12 AND created_at + tries*tries*60 <= ? ORDER BY id LIMIT 10", now)
	if err != nil {
		s.Log.Error("alerte", "erreur", err.Error())
		return
	}
	var list []Alert
	for rows.Next() {
		var a Alert
		if rows.Scan(&a.ID, &a.Text) == nil {
			list = append(list, a)
		}
	}
	rows.Close()
	for _, a := range list {
		if err := s.SendTelegram(ctx, a.Text); err != nil {
			s.Log.Warn("alerte Telegram non envoyée", "raison", err.Error())
			_, _ = s.DB.Exec("UPDATE alerts SET tries = tries+1 WHERE id = ?", a.ID)
			continue
		}
		_, _ = s.DB.Exec("UPDATE alerts SET sent_at = ? WHERE id = ?", s.Now().Unix(), a.ID)
	}
}

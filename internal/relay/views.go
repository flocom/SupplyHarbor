package relay

import "time"

// CJInUse nomme les comptes CJ sans liste blanche utilisés depuis 24 h : au plus 3 par adresse IP.
func (s *Service) CJInUse() ([]string, error) {
	rows, err := s.DB.Query(`SELECT `+cjUser+` FROM cj_ip i JOIN accounts a ON a.id = i.account_id
		WHERE i.last_at > ? AND a.ip_whitelist = 0 ORDER BY a.name`, s.Now().Add(-24*time.Hour).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

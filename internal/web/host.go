package web

import (
	"context"

	"github.com/flocom/supplyharbor/internal/cloudflare"
)

// Host est ce que les pages demandent au processus (paquet app).
type Host interface {
	// Zones liste les domaines visibles avec un jeton d'API Cloudflare.
	Zones(ctx context.Context, token string) ([]cloudflare.Zone, error)
	// CreateTunnel crée ou réutilise le tunnel définitif, garde son jeton (chiffré) et le démarre.
	// Elle rend l'adresse « https://nom ». Le jeton d'API n'est jamais gardé. Le tunnel en service
	// continue jusqu'à AddressConfirmed.
	CreateTunnel(ctx context.Context, token string, z cloudflare.Zone, host string) (address string, err error)
	// Protect met /admin de cette adresse derrière Cloudflare Access, pour cet e-mail. Le jeton d'API
	// n'est jamais gardé.
	Protect(ctx context.Context, token string, z cloudflare.Zone, host, email string) (cloudflare.Access, error)
	// Verify vérifie depuis Internet que l'adresse mène à ce relais, et que access garde /admin.
	Verify(ctx context.Context, address string, access cloudflare.Access) error
	// AddressConfirmed est appelée une fois l'adresse vérifiée et enregistrée : le nouveau tunnel
	// remplace l'ancien. external : l'adresse passe par un tunnel que le relais ne gère pas.
	AddressConfirmed(address string, external bool)
	// AddressCancelled abandonne un tunnel créé mais pas confirmé.
	AddressCancelled()
	// Finished ferme l'accès temporaire, une fois la réponse en cours envoyée.
	Finished()
	// NewCode affiche un nouveau code d'installation dans les journaux (après 5 essais ratés).
	NewCode() error
	// TunnelState décrit le tunnel définitif : "connecté", "déconnecté" ou "externe".
	TunnelState() string
	// LocalService est l'adresse locale à renseigner dans un tunnel existant.
	LocalService() string
	// PublicIP est l'adresse IPv4 avec laquelle le serveur sort sur Internet ("" : introuvable).
	PublicIP(ctx context.Context) string
	// Version du logiciel.
	Version() string
	// UpdateNow cherche une nouvelle version et lance son installation. Elle rend le message à afficher.
	UpdateNow(ctx context.Context) (string, error)
}

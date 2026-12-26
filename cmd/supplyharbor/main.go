// Commande supplyharbor : le relais entre vos boutiques et vos fournisseurs.
package main

import (
	"os"
	"runtime/debug"
	_ "time/tzdata" // fuseaux horaires : l'image n'en contient pas

	"github.com/flocom/supplyharbor/internal/app"
)

func main() {
	debug.SetMemoryLimit(110 << 20) // Le conteneur a 256 Mo, partagés avec cloudflared.
	app.Launch(app.Defaults(), os.Args[1:], os.Stdout)
	os.Exit(app.Main(app.Defaults(), os.Args[1:], os.Stdin, os.Stdout))
}

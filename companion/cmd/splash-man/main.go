// Command splash-man is the shared Splash manager CLI: start, status, stop,
// and pi (launch Pi on one verified managed model).
package main

import (
	"os"

	"github.com/cltec/pi-splash-stats/companion/internal/manager"
)

func main() {
	os.Exit(manager.Run(os.Args[1:]))
}

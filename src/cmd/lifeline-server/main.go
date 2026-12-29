// Command lifeline-server is the service that devices call and where operators
// wait for them.
package main

import (
	"cmp"
	"context"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/relay"
)

func main() {
	proxies, err := strconv.Atoi(cmp.Or(os.Getenv("TRUSTED_PROXIES"), "0"))
	if err != nil {
		log.Fatalf("TRUSTED_PROXIES is the number of proxies in front of this service: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	err = relay.Run(ctx, relay.Config{
		Data:           cmp.Or(os.Getenv("DATA_DIR"), "/data"),
		Trust:          "/trust",
		Listen:         ":" + cmp.Or(os.Getenv("PORT"), "8080"),
		TLSCert:        os.Getenv("TLS_CERT"),
		TLSKey:         os.Getenv("TLS_KEY"),
		TrustedProxies: proxies,
	})
	if err != nil {
		log.Fatal(err)
	}
}

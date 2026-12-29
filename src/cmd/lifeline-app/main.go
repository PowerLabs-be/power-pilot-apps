// Command lifeline-app is Power Pilot Lifeline on a device.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the image has no files with time zones

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/app"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/supervisor"
)

// version is set by the build.
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	err := app.Run(ctx, app.Config{
		Data:       "/data",
		Trust:      "/trust",
		Version:    version,
		SSH:        ":8022",
		Web:        ":8099",
		Supervisor: supervisor.New(os.Getenv("SUPERVISOR_SOCKET"), os.Getenv("SUPERVISOR_TOKEN")),
		Minute:     time.Minute,
	})
	if err != nil {
		log.Fatal(err)
	}
}

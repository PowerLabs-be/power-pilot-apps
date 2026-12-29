// Command fakesupervisor lets the test of the images run without a device.
package main

import (
	"log"
	"net"
	"net/http"
	"os"

	"github.com/PowerLabs-be/power-pilot-apps/src/integration/fake"
)

func main() {
	socket, core := os.Args[1], os.Args[2]
	supervisor, err := fake.New(core)
	if err != nil {
		log.Fatal(err)
	}
	os.Remove(socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		log.Fatal(err)
	}
	log.Fatal(http.Serve(listener, supervisor))
}

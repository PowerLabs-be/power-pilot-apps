// Command check fails when a folder does not say who may connect and which
// service to call. The build of an image runs it.
package main

import (
	"fmt"
	"log"
	"os"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

func main() {
	log.SetFlags(0)
	operators, err := trust.Operators(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	servers, err := trust.Servers(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	for _, o := range operators {
		fmt.Printf("operator %s, %s\n", o.Name, o.Key.Type())
	}
	for _, s := range servers {
		fmt.Printf("service %s\n", s)
	}
}

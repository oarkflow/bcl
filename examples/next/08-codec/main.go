// Command codec demonstrates decoding BCL into a Go struct and encoding it
// back. Run from the repository root:
//
//	go run ./examples/next/08-codec
package main

import (
	"fmt"
	"log"

	"github.com/oarkflow/bcl"
)

type Server struct {
	Address string `bcl:"address"`
	Workers int    `bcl:"workers"`
}

type Config struct {
	Name   string `bcl:"name"`
	Server Server `bcl:"server"`
}

func main() {
	src := []byte("name \"billing\"\n\nserver {\n  address \":8080\"\n  workers 4\n}\n")
	var cfg Config
	if err := bcl.Unmarshal(src, &cfg); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("decoded: %+v\n", cfg)

	out, err := bcl.Marshal(cfg)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("encoded:\n%s", out)
}

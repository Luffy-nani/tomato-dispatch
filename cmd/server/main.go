package main

import (
	"flag" 
	"fmt"
	"log/slog" //for structured logging 
	"os"
)

func main() {
	role := flag.String("role", "all", "server role: all, api, or worker")
	flag.Parse()

	if !validRole(*role) {
		fmt.Fprintf(os.Stderr, "invalid --role %q: must be all, api, or worker\n", *role)
		os.Exit(2)
	}

	slog.Info("selected role", "role", *role)
}

func validRole(role string) bool {
	switch role {
	case "all", "api", "worker":
		return true
	default:
		return false
	}
}

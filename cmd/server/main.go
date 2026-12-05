package main

import (
	"log"
	"net/http"

	"example.invalid/annot-47760"
)

func main() {
	store := venue.NewStore(0, 24*60)
	handler := venue.NewHandler(store)
	addr := ":8080"
	log.Printf("venue scheduling service listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, handler.Mux()))
}

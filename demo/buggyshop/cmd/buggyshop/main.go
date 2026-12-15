// Command buggyshop serves the demo API.
package main

import (
	"context"
	"log"
	"net/http"
	"os"

	"github.com/gauriiiiiiiiiiii/InterLeave/demo/buggyshop"
)

func main() {
	pool, err := buggyshop.OpenPool(context.Background(), os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	log.Print("buggyshop listening on :8080")
	log.Fatal(http.ListenAndServe(":8080", buggyshop.Handler(pool)))
}

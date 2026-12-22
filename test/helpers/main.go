// Command helpers stands in for outside services in the tests: an S3 store.
// It is a module of its own, so the panel doesn't depend on these packages.
package main

import (
	"log"
	"net/http"
	"os"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

func main() {
	b := s3mem.New()
	if err := b.CreateBucket("backups"); err != nil {
		log.Fatal(err)
	}
	log.Fatal(http.ListenAndServe(os.Args[1], gofakes3.New(b).Server()))
}

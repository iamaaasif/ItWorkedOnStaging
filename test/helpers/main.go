// Command helpers stands in for outside services in the tests: an S3 store, and
// with "cloud" as its first argument Cloudflare and Let's Encrypt.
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
	if a := os.Args[1:]; len(a) == 5 && a[0] == "cloud" {
		runCloud(a[1], a[2], a[3], a[4])
	}
	b := s3mem.New()
	if err := b.CreateBucket("backups"); err != nil {
		log.Fatal(err)
	}
	log.Fatal(http.ListenAndServe(os.Args[1], gofakes3.New(b).Server()))
}

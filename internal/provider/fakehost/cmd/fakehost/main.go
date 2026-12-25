// Command fakehost serves the in-memory Git host without Docker and without the
// lab. It starts empty; /control/ creates repositories and plays the developers.
// git.url is http://<listen>/<collection>/<project>.
package main

import (
	"flag"
	"log"
	"net/http"

	"bento/internal/provider/fakehost"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:7990", "address to listen on")
	token := flag.String("token", "", "accepted token; empty accepts any")
	flag.Parse()
	log.Printf("fake Git host on http://%s, control surface below /control/", *listen)
	log.Fatal(http.ListenAndServe(*listen, fakehost.New(*token)))
}

// Command smtpsink accepts mail over plain SMTP and writes each message, with
// its text parts decoded, to a directory. The browser job points a generated
// app at it so the activation and password reset links can be followed the
// way a user follows them, instead of activating the account behind the app's
// back in its database.
//
// It is a test fixture, not a mail server: no TLS, no AUTH, no relaying, and
// one file per message named by arrival order.
//
//	go run ./scripts/browser-e2e/smtpsink -addr 127.0.0.1:2525 -dir /tmp/mail
package main

import (
	"flag"
	"log"
	"net"
	"os"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:2525", "address to listen on")
	dir := flag.String("dir", "mail", "directory to write messages to")
	flag.Parse()

	if err := os.MkdirAll(*dir, 0o755); err != nil {
		log.Fatal(err)
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("smtpsink listening on %s, writing to %s", ln.Addr(), *dir)
	log.Fatal(serve(ln, *dir))
}

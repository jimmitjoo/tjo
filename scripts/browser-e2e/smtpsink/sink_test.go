package main

import (
	"net"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The links in tjo's mail are long enough that quoted-printable wraps them
// and escapes their "=" signs. The browser job searches the stored message for
// the link, so the sink has to store it decoded.
func TestSinkStoresDecodedTextParts(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serve(ln, dir)

	link := "http://localhost:4111/activate-account?email=ada%40example.com&hash=" + strings.Repeat("a", 90)
	encoded := strings.ReplaceAll(link, "=", "=3D")
	encoded = encoded[:60] + "=\r\n" + encoded[60:]
	body := "Subject: Activate\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=b1\r\n\r\n" +
		"--b1\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" +
		encoded + "\r\n" +
		"--b1\r\nContent-Type: image/png\r\n\r\nnot text\r\n" +
		"--b1--\r\n"

	if err := smtp.SendMail(ln.Addr().String(), nil, "app@example.com", []string{"ada@example.com"}, []byte(body)); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dir, "0001.txt"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	if !strings.Contains(s, "To: ada@example.com") {
		t.Errorf("recipient missing:\n%s", s)
	}
	if !strings.Contains(s, link) {
		t.Errorf("decoded link missing:\n%s", s)
	}
	if strings.Contains(s, "not text") {
		t.Errorf("a non-text part was stored:\n%s", s)
	}
}

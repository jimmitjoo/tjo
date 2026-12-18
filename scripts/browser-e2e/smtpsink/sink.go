package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// serve accepts connections until the listener is closed.
func serve(ln net.Listener, dir string) error {
	s := &sink{dir: dir}
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.handle(conn)
	}
}

type sink struct {
	dir string
	mu  sync.Mutex
	n   int
}

// handle speaks just enough SMTP for a client that sends without TLS or AUTH.
func (s *sink) handle(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	reply := func(line string) {
		w.WriteString(line + "\r\n")
		w.Flush()
	}

	reply("220 smtpsink ready")
	var rcpts []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			w.WriteString("250-smtpsink\r\n")
			reply("250 8BITMIME")
		case strings.HasPrefix(cmd, "HELO"):
			reply("250 smtpsink")
		case strings.HasPrefix(cmd, "MAIL FROM"):
			rcpts = nil
			reply("250 OK")
		case strings.HasPrefix(cmd, "RCPT TO"):
			rcpts = append(rcpts, strings.Trim(strings.TrimSpace(line[len("RCPT TO:"):]), "<>"))
			reply("250 OK")
		case cmd == "DATA":
			reply("354 end with <CRLF>.<CRLF>")
			raw, err := readData(r)
			if err != nil {
				return
			}
			if err := s.write(rcpts, raw); err != nil {
				reply("451 " + err.Error())
				continue
			}
			reply("250 OK")
		case cmd == "RSET", cmd == "NOOP":
			reply("250 OK")
		case cmd == "QUIT":
			reply("221 bye")
			return
		default:
			reply("502 not implemented")
		}
	}
}

// readData reads the message up to the lone dot, undoing dot-stuffing.
func readData(r *bufio.Reader) ([]byte, error) {
	var buf bytes.Buffer
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if line == ".\r\n" || line == ".\n" {
			return buf.Bytes(), nil
		}
		buf.WriteString(strings.TrimPrefix(line, "."))
	}
}

// write stores the recipients, the subject and every text part, decoded, so a
// test can find a link with a plain substring search. Quoted-printable bodies
// split long URLs over lines and escape "=", which is why the raw message is
// not enough.
func (s *sink) write(rcpts []string, raw []byte) error {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "To: %s\n", strings.Join(rcpts, ", "))
	fmt.Fprintf(&out, "Subject: %s\n\n", msg.Header.Get("Subject"))
	if err := textParts(&out, msg.Header.Get("Content-Type"), msg.Header.Get("Content-Transfer-Encoding"), msg.Body); err != nil {
		return err
	}

	s.mu.Lock()
	s.n++
	name := filepath.Join(s.dir, fmt.Sprintf("%04d.txt", s.n))
	s.mu.Unlock()
	return os.WriteFile(name, out.Bytes(), 0o644)
}

func textParts(out io.Writer, contentType, encoding string, body io.Reader) error {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = "text/plain"
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(body, params["boundary"])
		for {
			p, err := mr.NextRawPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := textParts(out, p.Header.Get("Content-Type"), p.Header.Get("Content-Transfer-Encoding"), p); err != nil {
				return err
			}
		}
	}
	if !strings.HasPrefix(mediaType, "text/") {
		return nil
	}
	if strings.EqualFold(encoding, "quoted-printable") {
		body = quotedprintable.NewReader(body)
	}
	_, err = io.Copy(out, body)
	fmt.Fprintln(out)
	return err
}

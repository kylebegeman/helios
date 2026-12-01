package mail

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeSMTP speaks just enough SMTP to accept one message.
type fakeSMTP struct {
	auth string
	from string
	rcpt []string
	data string
}

func serve(t *testing.T) (*fakeSMTP, Server) {
	t.Helper()
	return serveReplies(t, "250 queued", "221 bye")
}

func serveReplies(t *testing.T, dataReply, quitReply string) (*fakeSMTP, Server) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	f := &fakeSMTP{}
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		w := func(s string) { conn.Write([]byte(s + "\r\n")) } //nolint:errcheck
		w("220 fake ESMTP")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, "EHLO"):
				w("250-fake")
				w("250 AUTH PLAIN")
			case strings.HasPrefix(line, "AUTH PLAIN "):
				f.auth = strings.TrimPrefix(line, "AUTH PLAIN ")
				w("235 ok")
			case strings.HasPrefix(line, "MAIL FROM:"):
				f.from = line
				w("250 ok")
			case strings.HasPrefix(line, "RCPT TO:"):
				f.rcpt = append(f.rcpt, line)
				w("250 ok")
			case line == "DATA":
				w("354 go")
				var b strings.Builder
				for {
					l, err := r.ReadString('\n')
					if err != nil || l == ".\r\n" {
						break
					}
					b.WriteString(l)
				}
				f.data = b.String()
				w(dataReply)
			case line == "QUIT":
				if quitReply != "" {
					w(quitReply)
				}
				return
			default:
				w("250 ok")
			}
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	p, _ := strconv.Atoi(port)
	return f, Server{Host: "127.0.0.1", Port: p, User: "bedrock", Password: "pw"}
}

func TestSendsAPlainTextMessageWithAuthToALocalServer(t *testing.T) {
	f, srv := serve(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Send(ctx, srv, Message{From: "bedrock@example.com", To: []string{"kyle@example.com", "ops@example.com"}, Subject: "hello is down", Body: "web isn't running\n.\nsecond line"})
	if err != nil {
		t.Fatal(err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(f.auth)
	if string(decoded) != "\x00bedrock\x00pw" {
		t.Fatalf("auth %q", decoded)
	}
	if f.from != "MAIL FROM:<bedrock@example.com>" || len(f.rcpt) != 2 || f.rcpt[1] != "RCPT TO:<ops@example.com>" {
		t.Fatalf("envelope %q %q", f.from, f.rcpt)
	}
	for _, want := range []string{"Subject: hello is down\r\n", "To: kyle@example.com, ops@example.com\r\n", "Content-Type: text/plain; charset=utf-8", "web isn't running\r\n..\r\nsecond line\r\n"} {
		if !strings.Contains(f.data, want) {
			t.Fatalf("message lacks %q:\n%s", want, f.data)
		}
	}
}

func TestRefusesAnUnencryptedRemoteServer(t *testing.T) {
	_, srv := serve(t)
	addr := net.JoinHostPort(srv.Host, strconv.Itoa(srv.Port))
	// Reach the fixture on loopback while enforcing the configured SMTP identity.
	srv.Host = "smtp.example.invalid"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := sendTo(ctx, srv, Message{From: "a@b", To: []string{"c@d"}, Subject: "x", Body: "y"}, addr)
	if err == nil || !strings.Contains(err.Error(), "doesn't offer STARTTLS") {
		t.Fatalf("expected a refusal after SMTP negotiation, got %v", err)
	}
}

func TestHeadersStayOnOneLineWhateverTheAddressesHold(t *testing.T) {
	m := Message{From: "a@b\r\nBcc: x@y", To: []string{"c@d\nBcc: z@w"}, Subject: "s\r\nX-Bad: y", Body: "hi"}
	headers, _, _ := strings.Cut(m.render(), "\r\n\r\n")
	for _, line := range strings.Split(headers, "\r\n") {
		if strings.HasPrefix(line, "Bcc:") || strings.HasPrefix(line, "X-Bad:") {
			t.Fatalf("a header was injected: %q", headers)
		}
	}
	if !strings.Contains(headers, "From: a@b  Bcc: x@y") {
		t.Fatalf("the address was not kept on its line: %q", headers)
	}
}

func TestAcceptedMailStaysDeliveredWhenTheServerCannotFinishQuit(t *testing.T) {
	for _, reply := range []string{"", "451 closing session failed"} {
		t.Run(reply, func(t *testing.T) {
			_, server := serveReplies(t, "250 queued", reply)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := Send(ctx, server, Message{From: "a@example.com", To: []string{"b@example.com"}, Body: "hello"}); err != nil {
				t.Fatalf("the server accepted the message, but delivery was reported failed: %v", err)
			}
		})
	}
}

func TestRejectedMailStillFailsBeforeQuit(t *testing.T) {
	_, server := serveReplies(t, "451 queue unavailable", "221 bye")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := Send(ctx, server, Message{From: "a@example.com", To: []string{"b@example.com"}, Body: "hello"}); err == nil {
		t.Fatal("a rejected message was reported delivered")
	}
}

func TestMailErrorsOmitServerTextAndPreserveSMTPRefusalCodes(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		code        int
	}{
		{"refused", "451 fixture-private-note", 451},
		{"malformed", "fixture-private-note", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, server := serveReplies(t, tc.reply, "221 bye")
			err := Send(t.Context(), server, Message{From: "a@example.com", To: []string{"b@example.com"}})
			if err == nil || strings.Contains(err.Error(), "fixture-private-note") {
				t.Fatalf("unexpected mail error: %v", err)
			}
			if tc.code != 0 {
				var reply *textproto.Error
				if !errors.As(err, &reply) || reply.Code != tc.code || strings.Contains(reply.Msg, "fixture-private-note") {
					t.Fatalf("expected a safe SMTP %d refusal: %v", tc.code, err)
				}
			}
		})
	}
}

func TestLoginErrorsOmitTheChallenge(t *testing.T) {
	a := &plainOrLogin{login: true}
	if _, err := a.Next([]byte("fixture-private-note"), true); err == nil || strings.Contains(err.Error(), "fixture-private-note") {
		t.Fatalf("unexpected LOGIN error: %v", err)
	}
}

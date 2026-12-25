//go:build integration

package server

import (
	"net"
	"net/textproto"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/config"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// TestMailCopyRepeatsDeliveredMailIntegration replaces an invoice mail between
// the request for it and its delivery. The company's copy says what the neighbor
// got, and the request whose mail had already gone out sends no copy.
func TestMailCopyRepeatsDeliveredMailIntegration(t *testing.T) {
	e := newItEnv(t)
	cfg, received := recordMails(t)
	s := &Server{store: e.st, cfg: cfg}
	key := "copy:" + e.uname
	t.Cleanup(func() {
		if _, err := e.pool.ExecContext(e.ctx, `DELETE FROM mail_outbox WHERE delivery_key=$1`, key); err != nil {
			t.Error(err)
		}
	})
	request := func(amount int64) int64 {
		t.Helper()
		open := decimal.NewFromInt(amount)
		intent, created, err := e.st.CreateMailIntent(e.ctx, store.OutboxMail{
			Kind: "beleg", Recipient: "neighbor@example.invalid", Subject: "Demand " + open.String(), Body: "b",
			AttName: open.String() + ".pdf", AttType: "application/pdf", AttData: []byte("synthetic"),
			Meta: store.OutboxMeta{OpenAmount: &open}, DeliveryKey: key, RetryFailed: true,
		})
		if err != nil || !created {
			t.Fatalf("request for %s: created=%t, error %v", open, created, err)
		}
		return intent.ID
	}
	company := models.Company{MailCC: "copy@example.invalid"}
	first := request(100)
	second := request(60)

	status, sent, err := s.attemptMail(e.ctx, first)
	if err != nil || status != store.MailStatusSent {
		t.Fatalf("first request: status %s, error %v", status, err)
	}
	s.sendMailCopy(e.ctx, company, sent)
	if len(received) != 2 {
		t.Fatalf("%d mails, want the delivered one and its copy", len(received))
	}
	for _, want := range [][]string{
		{"To: neighbor@example.invalid", "Subject: Demand 60", `filename="60.pdf"`},
		{"To: copy@example.invalid", "Subject: [Kopie] Demand 60", `filename="60.pdf"`},
	} {
		message := <-received
		for _, line := range want {
			if !strings.Contains(message, line+"\n") {
				t.Errorf("mail lacks %q:\n%s", line, message)
			}
		}
	}

	status, sent, err = s.attemptMail(e.ctx, second)
	if err != nil || status != store.MailStatusSent {
		t.Fatalf("second request: status %s, error %v", status, err)
	}
	s.sendMailCopy(e.ctx, company, sent)
	if len(received) != 0 {
		t.Fatalf("a request that sent nothing made a copy:\n%s", <-received)
	}
}

// recordMails runs a mail server that accepts every mail and passes it on.
func recordMails(t *testing.T) (*config.Config, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	received := make(chan string, 8)
	serve := func(client *textproto.Conn) {
		defer func() { _ = client.Close() }()
		reply := "220 synthetic"
		for client.PrintfLine("%s", reply) == nil {
			command, err := client.ReadLine()
			if err != nil {
				return
			}
			reply = "250 ok"
			if command == "DATA" {
				if client.PrintfLine("354 go") != nil {
					return
				}
				message, err := client.ReadDotBytes()
				if err != nil {
					return
				}
				received <- string(message)
			}
		}
	}
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			serve(textproto.NewConn(connection))
		}
	}()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return &config.Config{SMTPHost: host, SMTPPort: port, SMTPFrom: "synthetic@example.invalid"}, received
}

package server

import (
	"context"
	"log/slog"
	"strings"

	"github.com/d0linger/treckrr/internal/mail"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// ---- E-Mail-Vorlagen und Kopie-Empfänger (Ausbaukarte 99) ------------------
//
// The same three-line German body was written out in three places (Beleg mail,
// single Mahnung, batch Mahnung). One composer instead, so the wording — and
// the operator's own signature — lives in exactly one spot.

// mailBody builds the outgoing plain-text body. The signature comes from the
// Betriebsdaten; empty falls back to the wording that was hard-coded before,
// so a farm that configures nothing sees no change. The sender fallback is
// derived HERE: it used to be a parameter every caller computed with the same
// four lines, and the fallback name lived in three files.
func mailBody(company models.Company, recipientName, intro string) string {
	sig := strings.TrimSpace(company.MailSignature)
	if sig == "" {
		from := strings.TrimSpace(company.Name)
		if from == "" {
			from = "Ihr Maschinenring"
		}
		sig = "Mit freundlichen Grüßen\n" + from
	}
	return "Guten Tag " + recipientName + ",\n\n" + intro + "\n\n" + sig
}

// sentMail is what one attempt handed to the mail server.
type sentMail struct {
	subject, body string
	attachments   []mail.Attachment
}

// attemptMail sends one mail of the outbox right away. It also returns what went
// out, or nil if this attempt sent nothing: a later request may have replaced the
// mail that the caller asked for, or already sent it.
func (s *Server) attemptMail(ctx context.Context, id int64) (status string, sent *sentMail, err error) {
	status, err = s.store.AttemptMail(ctx, id,
		func(ctx context.Context, messageID, to, subject, body, attName, attType string, attData []byte) error {
			sent = &sentMail{subject, body, []mail.Attachment{{Filename: attName, ContentType: attType, Data: attData}}}
			return mail.SendWithMessageID(ctx, s.cfg, to, subject, body, sent.attachments, messageID)
		})
	return status, sent, err
}

// sendMailCopy delivers a copy of a delivered mail to the configured CC
// address. It is best-effort ON PURPOSE: the neighbor already has their
// document, and parking a failed copy for retry could deliver it twice to
// someone who did receive it. A failure is logged, not surfaced as an error on
// a send that succeeded.
func (s *Server) sendMailCopy(ctx context.Context, company models.Company, sent *sentMail) {
	cc := strings.TrimSpace(company.MailCC)
	if cc == "" || sent == nil {
		return
	}
	if err := mail.Send(ctx, s.cfg, cc, "[Kopie] "+sent.subject, sent.body, sent.attachments); err != nil {
		slog.Warn("mail copy to the configured CC failed", "err", sanitizeLog(err.Error()))
	}
}

// sendMailCopyAsync sends the CC copy outside the request path. A single-send
// handler already spent up to one SMTP budget on the neighbor's mail; a second
// synchronous dialog could push the redirect past the write deadline, so the
// operator would see an error for a mail that went out. The copy runs as a
// registered background task, so shutdown and restore drain it.
func (s *Server) sendMailCopyAsync(ctx context.Context, company models.Company, sent *sentMail) {
	if strings.TrimSpace(company.MailCC) == "" || sent == nil {
		return
	}
	s.goBackground(ctx, store.MailDeliveryBudget, func(copyCtx context.Context) {
		s.sendMailCopy(copyCtx, company, sent)
	})
}

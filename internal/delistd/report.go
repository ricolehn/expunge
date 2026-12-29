package delistd

import (
	"strings"
	"time"
)

// Report is the part of `delistd export --format json` Expunge uses.
type Report struct {
	Brokers []BrokerReport `json:"brokers"`
}

// Broker returns the entry for one broker, or an empty one.
func (r *Report) Broker(id string) BrokerReport {
	for _, b := range r.Brokers {
		if b.ID == id {
			return b
		}
	}
	return BrokerReport{ID: id}
}

// BrokerReport is what happened with one broker.
type BrokerReport struct {
	ID string `json:"broker_id"`
	// PipelineStatus is only used for the outcome of a confirmation link. Its
	// value "confirmed" also covers accepted links, so it never counts as a
	// deletion.
	PipelineStatus string     `json:"pipeline_status"`
	Requests       []Request  `json:"requests"`
	Responses      []Response `json:"responses"`
}

// Last returns the newest request, or nil if there is none.
func (b BrokerReport) Last() *Request {
	var last *Request
	for i := range b.Requests {
		if last == nil || !b.Requests[i].SentAt.Before(last.SentAt) {
			last = &b.Requests[i]
		}
	}
	return last
}

// Request is one attempt to email a broker.
type Request struct {
	SentAt    time.Time `json:"sent_at"`
	MessageID string    `json:"message_id"`
	Status    string    `json:"status"`
	Error     string    `json:"error"`
}

// StatusSent means that the mail server took the email.
const StatusSent = "sent"

// LimitReached and RecipientRefused read Delistd's error text, which its
// stability policy doesn't cover. The contract tests notice a new wording, and
// if they don't recognise it, the email only gets a few more attempts.
func (r Request) LimitReached() bool     { return strings.Contains(r.Error, "sending limit was reached") }
func (r Request) RecipientRefused() bool { return strings.HasPrefix(r.Error, "recipient rejected") }

// Failed reports whether the email certainly didn't go out. Everything else,
// including states added by a later Delistd, may have reached the broker and
// must not be sent again.
func (r Request) Failed() bool { return r.Status == "failed" }

// Response types, as in the export.
const (
	TypeSuccess      = "success"
	TypeNoData       = "no_data_held"
	TypeRejected     = "rejected"
	TypeForm         = "form_required"
	TypeConfirmation = "confirmation_required"
	TypePending      = "pending"
	TypeBounced      = "bounced"
)

// Pipeline states of a confirmation link.
const (
	LinkAccepted = "confirmed"
	LinkFailed   = "failed"
)

// Response is one reply from a broker.
type Response struct {
	ReceivedAt  time.Time `json:"received_at"`
	Type        string    `json:"type"`
	From        string    `json:"from"`
	Subject     string    `json:"subject"`
	Body        string    `json:"body"`
	FormURL     string    `json:"form_url"`
	ConfirmURL  string    `json:"confirm_url"`
	NeedsReview bool      `json:"needs_review"`
}

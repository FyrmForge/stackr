// Package smtp is the SMTP connector kind: one mail server the panel sends
// its account mail through, with the send mail capability.
package smtp

import (
	"crypto/tls"
	"errors"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// Kind is SMTP.
type Kind struct {
	// Offline: the panel sends through a mock transport (EMAIL_MOCK), so a
	// connection never dials the server to check it.
	Offline bool
	// tlsConfig replaces the default TLS settings, timeout opTimeout: a
	// test's trusted CA and short wait (export_test.go).
	tlsConfig *tls.Config
	timeout   time.Duration
}

func (Kind) Name() string  { return "smtp" }
func (Kind) Label() string { return "SMTP" }
func (Kind) Hint() string  { return "Send account mail through your mail server." }

func (k Kind) New() connectors.Conn {
	return &Conn{offline: k.Offline, tlsConf: k.tlsConfig, timeout: k.timeout}
}

const (
	// ModeSTARTTLS starts plain and upgrades (usually port 587).
	ModeSTARTTLS = "starttls"
	// ModeTLS is TLS from the first byte (usually port 465).
	ModeTLS = "tls"
)

var (
	lowPort  = 1.0
	highPort = 65535.0
)

func (Kind) Steps() []connectors.Step {
	return []connectors.Step{{
		Title: "Server",
		Intro: "The mail server stackr sends through.",
		Fields: []connectors.Field{
			{Name: "host", Label: "Host"},
			{Name: "port", Label: "Port", Type: connectors.FieldNumber, Lowest: &lowPort, Highest: &highPort},
			{Name: "tls", Label: "Encryption", Type: connectors.FieldChoice, Choices: []string{ModeSTARTTLS, ModeTLS}, ChoiceLabels: map[string]string{ModeSTARTTLS: "STARTTLS", ModeTLS: "TLS"}, Help: "STARTTLS is usually port 587, TLS port 465."},
			{Name: "username", Label: "Username", Optional: true},
			{Name: "password", Label: "Password", Secret: true, Optional: true},
			{Name: "from_name", Label: "From name", Optional: true},
			{Name: "from_address", Label: "From address"},
			{Name: "account_mail", Label: "Send account mail", Type: connectors.FieldSwitch, Help: "Invites and password mail."},
		},
	}}
}

// Conn is the one mail server: its settings blob, and the send mail
// capability.
type Conn struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	TLS         string `json:"tls"`
	Username    string `json:"username,omitempty"`
	Password    string `json:"password,omitempty"`
	FromName    string `json:"from_name,omitempty"`
	FromAddress string `json:"from_address"`
	AccountMail bool   `json:"account_mail"`

	offline bool
	tlsConf *tls.Config
	timeout time.Duration
}

func (c *Conn) Name() string { return "SMTP · " + c.Host }

// Values are the setup fields, for an update in place.
func (c *Conn) Values() map[string]string {
	return map[string]string{
		"host": c.Host, "port": strconv.Itoa(c.Port), "tls": c.TLS,
		"username": c.Username, "password": c.Password,
		"from_name": c.FromName, "from_address": c.FromAddress,
		"account_mail": strconv.FormatBool(c.AccountMail),
	}
}

// Setup takes the form's values; every bad one is named at once.
func (c *Conn) Setup(v map[string]string) error {
	c.Host = strings.TrimSpace(v["host"])
	c.TLS = v["tls"]
	c.Username, c.Password = strings.TrimSpace(v["username"]), v["password"]
	c.FromName, c.FromAddress = clean(v["from_name"]), strings.TrimSpace(v["from_address"])
	c.AccountMail = v["account_mail"] == "true"
	var bad []error
	if c.Host == "" || strings.ContainsAny(c.Host, " /\r\n") {
		bad = append(bad, errs.Invalidf("host", "Enter the mail server's host name"))
	}
	n, err := strconv.Atoi(strings.TrimSpace(v["port"]))
	if err != nil || n < 1 || n > 65535 {
		bad = append(bad, errs.Invalidf("port", "Enter a port from 1 to 65535"))
	}
	c.Port = n
	if c.TLS != ModeSTARTTLS && c.TLS != ModeTLS {
		bad = append(bad, errs.Invalidf("tls", "Pick STARTTLS or TLS"))
	}
	if a, err := mail.ParseAddress(c.FromAddress); err != nil || a.Address != c.FromAddress {
		bad = append(bad, errs.Invalidf("from_address", "Enter an email address"))
	}
	return errors.Join(bad...)
}

// clean drops CR, LF and NUL, which would end or corrupt a header line, and
// trims the ends.
func clean(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(s))
}

package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	shellTicketTTL  = 30 * time.Second
	shellTicketsMax = 3 // unused tickets kept per login session
	shellCoolOff    = 24 * time.Hour
	// adminGranted and adminRemoved are the user.admin detail words.
	adminGranted = "granted"
	adminRemoved = "removed"
)

// Why a node shell is refused. The handler tells them apart by these, not by
// the text.
const (
	ShellOff        = "setting off"
	ShellCoolingOff = "cooling off"
	ShellOffline    = "node offline"
	ShellTooOld     = "node too old"
)

// ShellRefusal is a refused node shell. Err is what the user reads.
type ShellRefusal struct {
	Reason string
	Err    error
}

func (e ShellRefusal) Error() string { return e.Err.Error() }
func (e ShellRefusal) Unwrap() error { return e.Err }

// errShellLink is the one answer for a ticket that is unknown, used, expired
// or presented by the wrong session, user or node.
var errShellLink = errs.Refused{Msg: "This shell link has expired. Open it again."}

// shellTicket is one unused ticket. Only its hash is kept.
type shellTicket struct {
	sessionID, userID, nodeID string
	expires                   time.Time
	seq                       uint64
}

// shellTickets is the set of unused tickets. Its zero value is ready.
// ponytail: in memory, one lock; a restart drops every ticket, so a shell
// asks for the password again.
type shellTickets struct {
	mu  sync.Mutex
	seq uint64
	m   map[[32]byte]shellTicket
}

// issueTicket makes a ticket for one shell and returns it. Expired tickets
// are swept, and the session's oldest unused ticket goes when it would have
// more than shellTicketsMax.
func (o *Orchestrator) issueTicket(sessionID, userID, nodeID string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	ticket := base64.RawURLEncoding.EncodeToString(b)
	t := &o.shells
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[[32]byte]shellTicket{}
	}
	now := time.Now()
	for k, v := range t.m {
		if !now.Before(v.expires) {
			delete(t.m, k)
		}
	}
	for {
		var oldest [32]byte
		n := 0
		for k, v := range t.m {
			if v.sessionID != sessionID {
				continue
			}
			n++
			if n == 1 || v.seq < t.m[oldest].seq {
				oldest = k
			}
		}
		if n < shellTicketsMax {
			break
		}
		delete(t.m, oldest)
	}
	t.seq++
	t.m[sha256.Sum256([]byte(ticket))] = shellTicket{
		sessionID: sessionID, userID: userID, nodeID: nodeID,
		expires: now.Add(shellTicketTTL), seq: t.seq,
	}
	return ticket, nil
}

// takeTicket uses a ticket once. It is removed whatever the answer, so a
// presented ticket that does not match is burnt.
func (o *Orchestrator) takeTicket(ticket, sessionID, userID, nodeID string) error {
	k := sha256.Sum256([]byte(ticket))
	t := &o.shells
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.m[k]
	delete(t.m, k)
	if !ok || !time.Now().Before(v.expires) || v.sessionID != sessionID || v.userID != userID || v.nodeID != nodeID {
		return errShellLink
	}
	return nil
}

// shellCoolingOff is when the user's hold ends: 24 hours after the newest row
// saying the password was set, changed or reset, the user was made admin, or
// the account was turned back on. Zero is no hold. A removed admin and a
// disable do not hold. An error means the log could not be read; the caller
// fails closed.
func (o *Orchestrator) shellCoolingOff(ctx context.Context, userID string) (time.Time, error) {
	since := time.Now().Add(-shellCoolOff)
	log := securitylog.New(o.store.SecurityEvents)
	var ends time.Time
	for _, action := range []string{securitylog.PasswordSet, securitylog.PasswordChange, securitylog.PasswordReset, securitylog.UserAdmin, securitylog.UserEnable} {
		rows, err := log.List(ctx, store.SecurityFilter{Action: action, TargetKind: "user", TargetID: userID, Since: since})
		if err != nil {
			return time.Time{}, err
		}
		for _, r := range rows {
			if r.Action == securitylog.UserAdmin && r.Detail != adminGranted {
				continue
			}
			if e := r.At.Add(shellCoolOff); e.After(ends) {
				ends = e
			}
		}
	}
	return ends, nil
}

// holdText says how long a hold of d still lasts, rounded up.
func holdText(d time.Duration) string {
	n, unit := int((d+time.Minute-1)/time.Minute), "minute"
	if n >= 60 {
		n, unit = (n+59)/60, "hour"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("Held for 24 hours after a password, admin or account change. Opens in %d %s.", n, unit)
}

// shellRow writes one node shell row about nodeID for by. A caller that hangs
// up does not get out of its row, and a held database does not hold the caller.
func (o *Orchestrator) shellRow(ctx context.Context, action string, by *Principal, nodeID, detail string, meta RequestMeta) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.shellLive.timing().db)
	defer cancel()
	return o.store.Tx(ctx, func(tx store.Tx) error {
		return audit(tx).Append(ctx, securitylog.Event{
			Action: action, ActorID: by.User.ID, KeyID: by.KeyID,
			TargetKind: "node", TargetID: nodeID, Detail: detail,
			IP: meta.IP, UserAgent: meta.agent(),
		})
	})
}

// refuse writes the refusal row and returns the typed refusal. A failed row
// is logged; the refusal stands.
func (o *Orchestrator) refuse(ctx context.Context, by *Principal, nodeID, name, reason string, meta RequestMeta, err error) error {
	if rerr := o.shellRow(ctx, securitylog.NodeShellRefused, by, nodeID, reason+", "+name, meta); rerr != nil {
		slog.Error("audit", "action", securitylog.NodeShellRefused, "error", rerr.Error())
	}
	return ShellRefusal{Reason: reason, Err: err}
}

// shellRefusal runs the checks a shell needs before the password: the switch,
// the cooling off, the node, its age. Reason is "" when a shell may open. It
// writes no row, so the status row and the ticket read the same answer.
func (o *Orchestrator) shellRefusal(ctx context.Context, userID, nodeID string) (ShellRefusal, error) {
	// a held database fails the checks closed, whoever asks
	ctx, cancel := context.WithTimeout(ctx, o.shellLive.timing().db)
	defer cancel()
	on, err := o.settings.Get(ctx, "node_shell")
	if err != nil {
		return ShellRefusal{}, err
	}
	if !nodeShellOn(on) {
		return ShellRefusal{Reason: ShellOff, Err: errs.Conflict{Msg: "Node shells are off."}}, nil
	}
	ends, err := o.shellCoolingOff(ctx, userID)
	if err != nil {
		return ShellRefusal{}, err
	}
	if left := time.Until(ends); left > 0 {
		return ShellRefusal{Reason: ShellCoolingOff, Err: errs.Conflict{Msg: holdText(left)}}, nil
	}
	var down *NodeDownError
	if err := o.nodeUp(ctx, nodeID); errors.As(err, &down) {
		return ShellRefusal{Reason: ShellOffline, Err: errs.Conflict{Msg: "The node is offline."}}, nil
	} else if err != nil {
		return ShellRefusal{}, err
	}
	if err := o.gate(ctx, nodeID, true); err != nil {
		return ShellRefusal{Reason: ShellTooOld, Err: err}, nil
	}
	return ShellRefusal{}, nil
}

// NodeShellState is what the Shell tab says about a node before anyone types
// a password: Reason is "" when the Open shell button may show. It writes
// nothing; the caller has already found the node.
func (o *Orchestrator) NodeShellState(ctx context.Context, userID, nodeID string) (ShellRefusal, error) {
	return o.shellRefusal(ctx, userID, nodeID)
}

// NodeShellTicket checks everything a shell needs before the helper starts:
// the switch, the cooling off, the node, the password. On success it returns
// the ticket the browser sends over the socket.
func (o *Orchestrator) NodeShellTicket(ctx context.Context, by *Principal, sessionID, nodeID, password string, meta RequestMeta) (string, error) {
	if by == nil || by.KeyID != "" || sessionID == "" {
		return "", errs.ErrRefused
	}
	ctx, cancel := context.WithTimeout(ctx, o.shellLive.timing().db) // one for the whole call
	defer cancel()
	n, err := o.store.Nodes.Get(ctx, nodeID)
	if err != nil {
		return "", err
	}
	r, err := o.shellRefusal(ctx, by.User.ID, nodeID)
	if err != nil {
		return "", err
	}
	if r.Reason != "" {
		return "", o.refuse(ctx, by, nodeID, n.Name, r.Reason, meta, r.Err)
	}
	// a wrong password writes its own password.refused row
	if err := o.checkPassword(ctx, by.User.ID, password, "node shell", meta); err != nil {
		return "", err
	}
	return o.issueTicket(sessionID, by.User.ID, nodeID)
}

// NodeShellOn is the node shell switch, for the Nodes list's Shell buttons.
func (o *Orchestrator) NodeShellOn(ctx context.Context) (bool, error) {
	v, err := o.settings.Get(ctx, "node_shell")
	return nodeShellOn(v), err
}

package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// Serve is the connector side of the wire for any Go kind: each request
// builds a connection with the kind's New, decodes the request's settings
// into it, answers the question, and maps a refusal to its wire form.
func Serve(kind connectors.Kind) http.Handler {
	s := server{kind: kind}
	routes := map[string]func(context.Context, connectors.Conn, request) (any, error){
		PathSetup: s.setup, PathValidate: s.validate, PathShow: s.show,
		PathZones: s.zones, PathGet: s.get, PathAppend: s.append, PathSet: s.set,
		PathDelete: s.delete, PathReplace: s.replace, PathTakeover: s.takeover,
		PathTrusted: s.trusted, PathFacts: s.facts,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == Health && r.Method == http.MethodGet {
			send(w, http.StatusOK, map[string]int{"contract": 1})
			return
		}
		h, ok := routes[r.URL.Path]
		switch {
		case !ok:
			fail(w, http.StatusNotFound, kindRefused, "no such question")
			return
		case r.Method != http.MethodPost:
			fail(w, http.StatusMethodNotAllowed, kindRefused, "questions are POSTs")
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
		if err != nil {
			fail(w, http.StatusRequestEntityTooLarge, kindRefused, "the request is too large")
			return
		}
		var req request
		if err := json.Unmarshal(raw, &req); err != nil {
			fail(w, http.StatusBadRequest, kindRefused, "the request is not the JSON this wire takes")
			return
		}
		c := kind.New()
		if len(req.Settings) > 0 && string(req.Settings) != "null" {
			if err := json.Unmarshal(req.Settings, c); err != nil {
				fail(w, http.StatusBadRequest, kindRefused, "the settings do not fit this connector")
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), WriteTimeout)
		defer cancel()
		out, err := h(ctx, c, req)
		if err != nil {
			status, b := wireError(err)
			send(w, status, b)
			return
		}
		send(w, http.StatusOK, out)
	})
}

func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, kind, msg string) {
	var b errBody
	b.Error.Kind, b.Error.Message = kind, msg
	send(w, status, b)
}

// wireError is err in its wire form and status.
func wireError(err error) (int, errBody) {
	var b errBody
	if inv := errs.Invalids(err); len(inv) > 0 {
		b.Error.Kind = kindInvalid
		for _, v := range inv {
			b.Error.Fields = append(b.Error.Fields, fieldErr{Field: v.Field, Message: v.Msg})
		}
		return http.StatusBadRequest, b
	}
	switch {
	case IsRetry(err), errors.Is(err, errs.ErrBusy), errors.Is(err, context.DeadlineExceeded):
		b.Error.Kind, b.Error.Message = kindRetry, err.Error()
		return http.StatusServiceUnavailable, b
	case errors.Is(err, errs.ErrRefused):
		b.Error.Kind, b.Error.Message = kindRefused, err.Error()
		return http.StatusForbidden, b
	}
	b.Error.Kind, b.Error.Message = kindRefused, err.Error()
	return http.StatusInternalServerError, b
}

type server struct{ kind connectors.Kind }

func unsupported(what string) error { return errs.Refusedf("this connector does not do %s", what) }

func (server) setup(_ context.Context, c connectors.Conn, r request) (any, error) {
	if err := c.Setup(r.Values); err != nil {
		return nil, err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return setupAnswer{Settings: b, Name: c.Name()}, nil
}

// validate asks a DNS connection for its zones, the check the panel makes.
func (server) validate(ctx context.Context, c connectors.Conn, _ request) (any, error) {
	if d, ok := connectors.DNSOf(c); ok {
		if _, err := d.Zones(ctx); err != nil {
			return nil, err
		}
	}
	return empty{}, nil
}

func (server) show(_ context.Context, c connectors.Conn, _ request) (any, error) {
	a := showAnswer{Name: c.Name(), Values: map[string]string{}}
	if v, ok := connectors.ValuerOf(c); ok {
		a.Values = v.Values()
	}
	return a, nil
}

func dns(c connectors.Conn, r request) (connectors.DNS, error) {
	d, ok := connectors.DNSOf(c)
	if !ok {
		return nil, unsupported("DNS")
	}
	if err := checkZone(r.Zone); err != nil {
		return nil, errs.Invalidf("zone", "%v", err)
	}
	return d, nil
}

func fromWire(rs []record) ([]libdns.Record, error) {
	out := make([]libdns.Record, len(rs))
	for i, w := range rs {
		if err := checkRecord(&w, ""); err != nil {
			return nil, errs.Invalidf("records", "%v", err)
		}
		out[i] = w.libdns()
	}
	return out, nil
}

func (server) zones(ctx context.Context, c connectors.Conn, _ request) (any, error) {
	d, ok := connectors.DNSOf(c)
	if !ok {
		return nil, unsupported("DNS")
	}
	zs, err := d.Zones(ctx)
	if err != nil {
		return nil, err
	}
	a := zonesAnswer{Zones: make([]zone, len(zs))}
	for i, z := range zs {
		a.Zones[i] = zone{Name: z.Name, OurDNS: z.OurDNS}
	}
	return a, nil
}

// recs runs one record call.
func recs(c connectors.Conn, r request, call func(connectors.DNS, []libdns.Record) ([]libdns.Record, error)) (any, error) {
	d, err := dns(c, r)
	if err != nil {
		return nil, err
	}
	in, err := fromWire(r.Records)
	if err != nil {
		return nil, err
	}
	out, err := call(d, in)
	if err != nil {
		return nil, err
	}
	return recordsAnswer{Records: toWire(out)}, nil
}

func (server) get(ctx context.Context, c connectors.Conn, r request) (any, error) {
	return recs(c, r, func(d connectors.DNS, _ []libdns.Record) ([]libdns.Record, error) { return d.Get(ctx, r.Zone) })
}

func (server) append(ctx context.Context, c connectors.Conn, r request) (any, error) {
	return recs(c, r, func(d connectors.DNS, in []libdns.Record) ([]libdns.Record, error) {
		return d.Append(ctx, r.Zone, in)
	})
}

func (server) set(ctx context.Context, c connectors.Conn, r request) (any, error) {
	return recs(c, r, func(d connectors.DNS, in []libdns.Record) ([]libdns.Record, error) {
		return d.Set(ctx, r.Zone, in)
	})
}

func (server) delete(ctx context.Context, c connectors.Conn, r request) (any, error) {
	return recs(c, r, func(d connectors.DNS, in []libdns.Record) ([]libdns.Record, error) {
		return d.Delete(ctx, r.Zone, in)
	})
}

// replace is the kind's own when it has one; else the deletes and then the
// adds, which is not one write.
func (server) replace(ctx context.Context, c connectors.Conn, r request) (any, error) {
	d, err := dns(c, r)
	if err != nil {
		return nil, err
	}
	del, err := fromWire(r.Del)
	if err != nil {
		return nil, err
	}
	put, err := fromWire(r.Put)
	if err != nil {
		return nil, err
	}
	if rd, ok := connectors.ReplaceOf(c); ok {
		return empty{}, rd.Replace(ctx, r.Zone, del, put)
	}
	if len(del) > 0 {
		if _, err := d.Delete(ctx, r.Zone, del); err != nil {
			return nil, err
		}
	}
	if len(put) > 0 {
		if _, err := d.Append(ctx, r.Zone, put); err != nil {
			return nil, err
		}
	}
	return empty{}, nil
}

func (server) takeover(ctx context.Context, c connectors.Conn, r request) (any, error) {
	d, err := dns(c, r)
	if err != nil {
		return nil, err
	}
	return empty{}, d.TakeOver(ctx, r.Zone)
}

func (server) trusted(ctx context.Context, c connectors.Conn, r request) (any, error) {
	t, ok := connectors.TileIngressOf(c)
	if !ok {
		return nil, unsupported("tile ingress")
	}
	ps, err := t.Trusted(ctx, r.Ingress)
	a := trustedAnswer{Ranges: make([]string, 0, len(ps))}
	for _, p := range ps {
		a.Ranges = append(a.Ranges, p.String())
	}
	if err != nil {
		a.Warning = err.Error()
	}
	return a, nil
}

func (server) facts(ctx context.Context, c connectors.Conn, r request) (any, error) {
	f, ok := connectors.FactsOf(c)
	if !ok {
		return factsAnswer{Facts: []fact{}}, nil
	}
	fs, err := f.DomainFacts(ctx, r.Zone)
	if err != nil {
		return nil, err
	}
	a := factsAnswer{Facts: make([]fact, len(fs))}
	for i, x := range fs {
		a.Facts[i] = fact{Label: x.Label, Value: x.Value, Warning: x.Warning, LinkLabel: x.LinkLabel, LinkURL: x.LinkURL}
	}
	return a, nil
}

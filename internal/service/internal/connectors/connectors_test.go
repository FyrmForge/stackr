package connectors

import (
	"testing"

	"github.com/libdns/libdns"
)

func TestOptRecordIsRecord(t *testing.T) {
	var r libdns.Record = OptRecord{Rec: libdns.RR{Name: "a", Type: "A"}, Options: map[string]string{"proxied": "true"}}
	if r.RR().Name != "a" {
		t.Fatal("RR lost the record")
	}
}

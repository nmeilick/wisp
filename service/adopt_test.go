package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/session"
)

// adoptingBackend hands the manager sessions that "survived" an earlier manager.
type adoptingBackend struct {
	service.InProcess
	instance api.ID
	keep     []*session.Session
	specs    []api.Spec
}

func (b *adoptingBackend) Adopt(ctx context.Context, r service.AdoptRequest) (service.AdoptResult, error) {
	res := service.AdoptResult{Instance: b.instance, Epoch: 5}
	for i, spec := range b.specs {
		cfg := r.Config
		cfg.Spec = spec
		cfg.Number = 7 + i
		s, err := session.New(ctx, cfg)
		if err != nil {
			return res, err
		}
		in, err := s.Status(ctx)
		if err != nil {
			return res, err
		}
		b.keep = append(b.keep, s)
		res.Sessions = append(res.Sessions, service.Adopted{Session: s, Info: in})
	}
	return res, nil
}

func TestAdoptionKeepsIdentities(t *testing.T) {
	inst, _ := api.NewID(api.KindInstance, nil)
	be := &adoptingBackend{instance: inst, specs: []api.Spec{
		{Name: "old", Transport: api.TransportBridge},
		{Group: "g", Member: "m", Transport: api.TransportBridge},
	}}
	svc := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: t.TempDir()}
		c.Backend = be
	})
	ctx := ctxT(t)
	d, err := svc.Daemon(ctx)
	if err != nil || d.Epoch != 6 || d.Instance != inst {
		t.Fatalf("Daemon = %+v, %v; want epoch 6 of the adopted instance", d, err)
	}
	id, err := svc.Resolve(ctx, "7")
	if err != nil || id != be.keep[0].ID() {
		t.Fatalf("number 7 resolves to %s, %v", id, err)
	}
	if _, err := svc.Group(ctx, "g"); err != nil {
		t.Fatal(err)
	}
	es, err := svc.Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	if s := recv[api.Synced](t, es, nil); !strings.HasPrefix(s.Cursor, string(inst)+".6.") {
		t.Fatalf("cursor %q does not name the adopted instance and the new epoch", s.Cursor)
	}
	if n := status(t, bridge(t, svc, api.Spec{})).Number; n != 1 {
		t.Fatalf("a new session got number %d", n)
	}
}

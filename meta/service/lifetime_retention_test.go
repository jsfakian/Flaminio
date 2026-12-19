package service

import (
	"context"
	"testing"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/meta/domain"
	"github.com/flaminio/flaminio/meta/kv"
)

// Heartbeat expiry leaves the node record in place. Re-register must keep the
// service-owned lifetime. ForgetNode is #13 and is not on this base.
func TestIdentityLifetimeSurvivesHeartbeatExpiryAndReregister(t *testing.T) {
	backends(t, func(t *testing.T, store kv.KV) {
		s, _ := keyedService(t, store)
		ioA := identityIO("a")
		if err := registerStore(ioA, s, "a", "a:1", nil); err != nil {
			t.Fatal(err)
		}
		heartbeatStore(t, s, "a")
		if _, err := s.RegisterNode(ioA, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: altUUID("a")}}); err != nil {
			t.Fatal(err)
		}
		if got := nodeOf(t, s, "a"); got.StoreGeneration != 2 || got.StoreUuid != altUUID("a") {
			t.Fatalf("uuid change: %+v", got)
		}

		ctx := context.Background()
		if ok, err := store.Txn(ctx, nil, []kv.Op{{Key: aliveKey("a"), Delete: true}}); err != nil || !ok {
			t.Fatalf("expire heartbeat: %v %v", ok, err)
		}
		if got := nodeOf(t, s, "a"); got.Alive || got.StoreGeneration != 2 || got.StoreUuid != altUUID("a") {
			t.Fatalf("after heartbeat expiry: %+v", got)
		}
		life, ok, err := store.Get(ctx, domain.StoreLifetimeKey("a"))
		if err != nil || !ok {
			t.Fatalf("lifetime missing after heartbeat expiry: %v %v", ok, err)
		}
		decoded, err := domain.DecodeStoreLifetime(life.Value)
		if err != nil || decoded.Generation != 2 || decoded.LastUUID == nil || *decoded.LastUUID != altUUID("a") {
			t.Fatalf("lifetime after heartbeat expiry: %+v %v", decoded, err)
		}

		if err := registerStoreUUID(ioA, s, "a", "a:1", altUUID("a")); err != nil {
			t.Fatal(err)
		}
		if got := nodeOf(t, s, "a"); got.StoreGeneration != 2 || got.StoreUuid != altUUID("a") {
			t.Fatalf("re-register reset lifetime: %+v", got)
		}
		if _, err := s.RegisterNode(ioA, &metav1.RegisterNodeRequest{Node: &metav1.Node{Id: "a", Address: "a:1", StoreUuid: testStoreUUID("a")}}); err != nil {
			t.Fatal(err)
		}
		if got := nodeOf(t, s, "a"); got.StoreGeneration != 3 || got.StoreUuid != testStoreUUID("a") {
			t.Fatalf("A→B→A after re-register: %+v", got)
		}
	})
}

func registerStoreUUID(ctx context.Context, s *Service, id, addr, uuid string) error {
	_, err := s.RegisterNode(ctx, &metav1.RegisterNodeRequest{Node: &metav1.Node{
		Id: id, Address: addr, StoreUuid: uuid,
	}})
	return err
}

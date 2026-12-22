package kv

import (
	"context"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// lostReply commits the first transaction but loses its reply, so the retry fails its compares.
type lostReply struct {
	clientv3.KV
	clientv3.Lease
	commits, revokes int
}

type lostReplyTxn struct{ f *lostReply }

func (f *lostReply) Txn(context.Context) clientv3.Txn { return lostReplyTxn{f} }

func (x lostReplyTxn) If(...clientv3.Cmp) clientv3.Txn  { return x }
func (x lostReplyTxn) Then(...clientv3.Op) clientv3.Txn { return x }
func (x lostReplyTxn) Else(...clientv3.Op) clientv3.Txn { return x }

func (x lostReplyTxn) Commit() (*clientv3.TxnResponse, error) {
	x.f.commits++
	if x.f.commits == 1 {
		return nil, status.Error(codes.Unavailable, "reply lost")
	}
	return &clientv3.TxnResponse{}, nil
}

func (f *lostReply) Grant(context.Context, int64) (*clientv3.LeaseGrantResponse, error) {
	return &clientv3.LeaseGrantResponse{ID: 7}, nil
}

func (f *lostReply) Revoke(context.Context, clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error) {
	f.revokes++
	return &clientv3.LeaseRevokeResponse{}, nil
}

func TestLostCommitReplyKeepsTheLease(t *testing.T) {
	f := &lostReply{}
	c := clientv3.NewCtxClient(context.Background())
	c.KV, c.Lease = f, f
	_, ok, err := NewEtcd(c).TxnRev(context.Background(), []Cmp{{Key: "node", Rev: 1}}, []Op{{Key: "alive", Value: []byte("1"), TTL: time.Minute}})
	if err != nil || ok || f.commits != 2 {
		t.Fatalf("retried transaction: applied %v, %d commits, %v", ok, f.commits, err)
	}
	if f.revokes != 0 {
		t.Fatal("revoked the lease of a key the first commit may have written")
	}
}

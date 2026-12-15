package server

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type immediateFixtureStore struct {
	op   immediateOperation
	fail bool
}

func (s *immediateFixtureStore) load() (immediateOperation, error) { return s.op, nil }
func (s *immediateFixtureStore) compareAndSwap(a, b immediateOperation) error {
	if s.fail || !reflect.DeepEqual(s.op, a) {
		return errors.New("persistence refused")
	}
	s.op = b
	return nil
}

type immediateFixturePeer struct {
	phases []bool
	lose   bool
}

func (p *immediateFixturePeer) exchange(_ context.Context, _ []byte, _ immediateSelector, status bool) (*immediateReceipt, error) {
	p.phases = append(p.phases, status)
	if p.lose {
		return nil, errors.New("response lost")
	}
	return &immediateReceipt{Effect: "sha256:" + strings.Repeat("a", 64)}, nil
}
func TestImmediateDispatchPersistsBeforeOfferAndNeverReplays(t *testing.T) {
	ctx := context.Background()
	s := &immediateFixtureStore{fail: true}
	p := &immediateFixturePeer{lose: true}
	if deliverImmediateOnce(ctx, s, p) == nil || len(p.phases) != 0 {
		t.Fatal("uncommitted job offered")
	}
	s.fail = false
	if deliverImmediateOnce(ctx, s, p) == nil || !s.op.Attempted || !reflect.DeepEqual(p.phases, []bool{false}) {
		t.Fatal("offer not frozen")
	}
	restarted := &immediateFixtureStore{op: s.op}
	p.lose = false
	if deliverImmediateOnce(ctx, restarted, p) != nil || restarted.op.ReceiptEffect == "" || !reflect.DeepEqual(p.phases, []bool{false, true}) {
		t.Fatal("restart did not use only status")
	}
	if deliverImmediateOnce(ctx, restarted, p) != nil || len(p.phases) != 2 {
		t.Fatal("completed effect repeated")
	}
}

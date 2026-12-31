package main

import (
	"context"

	"github.com/wqfc09/unimi/unimifs/ledger"
)

type relayReceipt struct {
	File, Version  string
	Commit, Digest string
}

func (p projectOptions) relay(ctx context.Context, s *ledger.Store) (relayReceipt, error) {
	dest, err := projectPath(p.dest)
	if err != nil {
		return relayReceipt{}, err
	}
	v, err := s.Relay(ctx, p.actor, p.version, dest)
	if err != nil {
		return relayReceipt{}, err
	}
	return relayReceipt{dest, p.version, v.Commit, v.Digest}, nil
}

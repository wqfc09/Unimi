package event

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"
)

func fixtureEvent() Event {
	return Event{
		ID:              "ev_fixture",
		Type:            WorkStateChanged,
		At:              time.Date(2026, 1, 2, 3, 4, 5, 678000000, time.UTC),
		Node:            "node_a",
		Resource:        "w_fixture",
		Seq:             9223372036854775807,
		ResourceVersion: "18446744073709551616",
		Data:            json.RawMessage(`{"b":2,"a":"ok"}`),
	}
}

func fixtureKey() ed25519.PrivateKey {
	seed := make([]byte, ed25519.SeedSize)
	for index := range seed {
		seed[index] = byte(index)
	}
	return ed25519.NewKeyFromSeed(seed)
}

func TestSigningBytesEventVector(t *testing.T) {
	want := []byte(`{"domain":"unimi.event.v1","event":{"at":"2026-01-02T03:04:05.678Z","data":{"a":"ok","b":2},"id":"ev_fixture","node":"node_a","resource":"w_fixture","resource_version":"18446744073709551616","seq":"9223372036854775807","type":"work.state.changed"}}`)
	got, err := fixtureEvent().SigningBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("event signing bytes = %s, want %s", got, want)
	}
}

func TestSignVerifyEventVector(t *testing.T) {
	event, err := fixtureEvent().Sign(fixtureKey(), "node_a")
	if err != nil {
		t.Fatal(err)
	}
	if event.Signature == nil {
		t.Fatal("missing event signature metadata")
	}
	want := "4ifrHy9QRV3E38fAr+a0fTg8A3xj6S5UnyVrWQK+ClxHgEQ3oqx5ui6oOy4ePblmNeqM3skje0GQxlW31Q3+Bw=="
	if event.Signature.Domain != SignatureDomain || event.Signature.Algorithm != SignatureAlgorithm || event.Signature.KeyID != "node_a" || event.Signature.Signature != want {
		t.Fatalf("unexpected signature metadata: %+v", *event.Signature)
	}
	if err := event.Verify(fixtureKey().Public().(ed25519.PublicKey)); err != nil {
		t.Fatal(err)
	}
	event.Seq = 1
	if err := event.Verify(fixtureKey().Public().(ed25519.PublicKey)); err == nil {
		t.Fatal("changed sequence accepted")
	}
}

func TestSnapshotPresenceEventsAreSubscribable(t *testing.T) {
	for _, typ := range []string{SnapshotPresent, SnapshotLocateRequested} {
		if !ValidSubscriptionPattern(typ) {
			t.Fatalf("snapshot event %q is not subscribable", typ)
		}
	}
}

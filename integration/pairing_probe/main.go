// pairing_probe 是隔离的跨机配对夹具，所有身份和数据库均随本次进程临时创建。
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/core/core/store"
)

func main() {
	if err := run(); err != nil {
		// 底层错误可能关联收到的秘密，终端只呈现固定文本。
		_, _ = fmt.Fprintln(os.Stderr, "pairing probe failed")
		os.Exit(1)
	}
}

type input struct {
	line string
	err  error
	eof  bool
}

func run() (retErr error) {
	if len(os.Args) != 2 || os.Args[1] != "serve" && os.Args[1] != "client" {
		return errors.New("expected serve or client")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	lines := make(chan input, 1)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 4096), 16<<10)
		for scanner.Scan() {
			select {
			case lines <- input{line: scanner.Text()}:
			case <-ctx.Done():
				return
			}
		}
		select {
		case lines <- input{err: scanner.Err(), eof: true}:
		case <-ctx.Done():
		}
	}()
	mode := os.Args[1]
	node, principal := "node_vps_probe", string(ids.NewPrincipal())
	var invitation peer.Invitation
	var code string
	if mode == "client" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case next := <-lines:
			if next.err != nil {
				return next.err
			}
			if next.eof {
				return io.EOF
			}
			code = next.line
		}
		var err error
		invitation, err = peer.ParseInvitation(code)
		if err != nil {
			return err
		}
		node, principal = "node_mac_probe", invitation.Principal()
	}
	home, err := os.MkdirTemp("", "unimi-pairing-probe-")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(home)) }()
	state, err := store.Open(ctx, filepath.Join(home, "state.db"), node)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, state.Close()) }()
	resources, err := resource.New(ctx, state, home, node, "minimal", "", nil)
	if err != nil {
		return err
	}
	nodes, err := resources.Nodes(ctx)
	if err != nil {
		return err
	}
	self := nodes[0]
	key, err := nodekey.LoadOrCreate(filepath.Join(home, "state", "node-key.pem"), false)
	if err != nil {
		return err
	}
	card := peer.Card{Node: self.ID, PublicKey: self.PublicKey, Label: self.Label, PathName: self.PathName, Profile: self.Profile, Platform: self.Platform}
	// 仅在新建的夹具数据库显式登记邀请码指定身份，不调用产品主人初始化。
	if _, err := state.DB().ExecContext(ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,'isolated pairing probe',1,?)`, principal, time.Now().UnixMilli()); err != nil {
		return err
	}
	manager, err := peer.NewInvitations(ctx, state, card, key)
	if err != nil {
		return err
	}
	if mode == "serve" {
		return serve(ctx, lines, home, state, manager, principal)
	}
	claim, err := peer.MakeClaim(invitation, principal, card, key)
	if err != nil {
		return err
	}
	receipt, err := peer.Pair(ctx, invitation, claim)
	if err != nil {
		return err
	}
	if receipt.Inviter.Node != "node_vps_probe" {
		return errors.New("unexpected probe peer")
	}
	if err := manager.Confirm(ctx, invitation, claim, receipt); err != nil {
		return err
	}
	recovered, err := peer.Pair(ctx, invitation, claim)
	if err != nil {
		return err
	}
	secrets, err := secretForms(code)
	if err != nil {
		return err
	}
	clean, err := secretFree(home, secrets)
	if err != nil {
		return err
	}
	var peers int
	if err := state.DB().QueryRowContext(ctx, `SELECT count(*) FROM res_node WHERE is_self=0 AND state='trusted'`).Scan(&peers); err != nil {
		return err
	}
	replayed := receipt.Signature == recovered.Signature
	if peers != 1 || !clean || !replayed {
		return errors.New("probe verification failed")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"node": node, "peer": receipt.Inviter.Node, "peer_verified": true, "receipt_recovered": replayed, "database_secret_free": clean})
}

func serve(ctx context.Context, lines <-chan input, home string, state *store.Store, manager *peer.Invitations, principal string) (retErr error) {
	server, err := peer.BootstrapServer("127.0.0.1:0", manager)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, server.Close()) }()
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	if _, err := fmt.Fprintln(os.Stdout, listener.Addr().String()); err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	var secrets [][]byte
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case next := <-lines:
			if next.err != nil {
				return next.err
			}
			if next.eof {
				return nil
			}
			var command struct {
				Command string `json:"command"`
				Address string `json:"address"`
			}
			if err := json.Unmarshal([]byte(next.line), &command); err != nil {
				return errors.New("invalid control message")
			}
			switch command.Command {
			case "issue":
				invitation, err := manager.Issue(ctx, principal, string(ids.NewMessage()), command.Address, time.Minute)
				if err != nil {
					return err
				}
				code := invitation.Encode()
				forms, err := secretForms(code)
				if err != nil {
					return err
				}
				secrets = append(secrets, forms...)
				if err := encoder.Encode(map[string]string{"code": code}); err != nil {
					return err
				}
			case "stats":
				var count int
				if err := state.DB().QueryRowContext(ctx, `SELECT count(*) FROM res_node WHERE is_self=0 AND state='trusted'`).Scan(&count); err != nil {
					return err
				}
				clean, err := secretFree(home, secrets)
				if err != nil {
					return err
				}
				if err := encoder.Encode(map[string]any{"node": "node_vps_probe", "trusted_peers": count, "database_secret_free": clean}); err != nil {
					return err
				}
			case "quit":
				return nil
			default:
				return errors.New("unknown control message")
			}
		}
	}
}

func secretForms(code string) ([][]byte, error) {
	raw, ok := strings.CutPrefix(code, "unimi-join:")
	if !ok {
		return nil, errors.New("invalid probe invitation")
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	var wire struct {
		Credential string `json:"credential"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, err
	}
	credential, err := base64.RawURLEncoding.DecodeString(wire.Credential)
	if err != nil || len(credential) != 32 {
		return nil, errors.New("invalid probe credential")
	}
	return [][]byte{[]byte(code), []byte(wire.Credential), credential}, nil
}

func secretFree(home string, secrets [][]byte) (bool, error) {
	clean := true
	err := filepath.WalkDir(home, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte("unimi-join:")) {
			clean = false
		}
		for _, secret := range secrets {
			if bytes.Contains(data, secret) {
				clean = false
			}
		}
		return nil
	})
	return clean, err
}

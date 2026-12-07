// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
)

const uniStatusSocketEnv = "UNI_STATUS_SOCKET"

type actionStatusEvent struct {
	Type            string `json:"type"`
	ID              uint64 `json:"id,omitempty"`
	Description     string `json:"description,omitempty"`
	StartedUnixNano int64  `json:"started_unix_nano,omitempty"`
	Total           int    `json:"total,omitempty"`
	Finished        int    `json:"finished,omitempty"`
}

type actionStatusServer struct {
	dir      string
	socket   string
	listener *net.UnixListener
	tui      *compactTUI

	closeOnce sync.Once
	done      chan struct{}
	workers   sync.WaitGroup
}

func startActionStatusServer(tui *compactTUI) (*actionStatusServer, error) {
	dir, err := os.MkdirTemp("", "uni-status-")
	if err != nil {
		return nil, fmt.Errorf("create status socket directory: %w", err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("chmod status socket directory: %w", err)
	}
	sockPath := filepath.Join(dir, "status.sock")
	addr, err := net.ResolveUnixAddr("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("resolve status socket: %w", err)
	}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("listen on status socket: %w", err)
	}
	server := &actionStatusServer{
		dir:      dir,
		socket:   sockPath,
		listener: listener,
		tui:      tui,
		done:     make(chan struct{}),
	}
	go server.acceptLoop()
	return server, nil
}

func (s *actionStatusServer) socketPath() string {
	if s == nil {
		return ""
	}
	return s.socket
}

func (s *actionStatusServer) acceptLoop() {
	defer close(s.done)
	var connID uint64
	for {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			return
		}
		connID++
		s.workers.Add(1)
		go s.serveConn(conn, connID)
	}
}

func (s *actionStatusServer) serveConn(conn *net.UnixConn, connID uint64) {
	defer s.workers.Done()
	defer conn.Close()

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), 512*1024)
	for scanner.Scan() {
		var ev actionStatusEvent
		if err := json.Unmarshal(scanner.Bytes(), &ev); err == nil && s.tui != nil {
			s.tui.handleActionEvent(ev, connID)
		}
	}
	if s.tui != nil {
		s.tui.handleActionEvent(actionStatusEvent{Type: "disconnect"}, connID)
	}
}

func (s *actionStatusServer) close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		_ = s.listener.Close()
		<-s.done
		s.workers.Wait()
		_ = os.RemoveAll(s.dir)
	})
}

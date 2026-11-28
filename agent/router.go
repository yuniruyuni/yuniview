package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The router mode follows a shared HAProxy's request log and sends each
// line as an access of the service and slot it was passed to, with that
// slot's own credential. Services without their own request records are
// seen this way at all; the others are counted on the same footing.
//
// Credentials are laid out as DIR/<service>/<slot>, as the attach script
// writes them, and HAProxy names a service's backend <service>_out and its
// servers by slot, as yunirun renders it.

var routeName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

type routerConfig struct {
	container, credentials, state string
	endpoint, socket              string
	limit                         uint64
	window                        time.Duration
}

type router struct {
	routerConfig
	ctx    context.Context
	wg     *sync.WaitGroup
	routes map[string]*queue
	// When the credentials were last looked for, so an unknown backend
	// doesn't make every line read the directory.
	scanned time.Time
}

// backendOf reads the service and slot an httplog line was passed to:
// the fourth field is backend/server.
func backendOf(line string) (service, slot string, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 4 || !strings.HasPrefix(fields[1], "[") {
		return "", "", false
	}
	backend, server, found := strings.Cut(fields[3], "/")
	service, out := strings.CutSuffix(backend, "_out")
	if !found || !out || !routeName.MatchString(service) || !routeName.MatchString(server) {
		return "", "", false
	}
	return service, server, true
}

// scan opens a queue and starts delivery for each credential not yet seen.
func (r *router) scan() error {
	r.scanned = time.Now()
	services, err := os.ReadDir(r.credentials)
	if err != nil {
		return err
	}
	for _, s := range services {
		if !s.IsDir() || !routeName.MatchString(s.Name()) {
			continue
		}
		slots, err := os.ReadDir(filepath.Join(r.credentials, s.Name()))
		if err != nil {
			log.Printf("router credentials of %s: %v", s.Name(), err)
			continue
		}
		for _, slot := range slots {
			key := s.Name() + "/" + slot.Name()
			if slot.IsDir() || !routeName.MatchString(slot.Name()) || r.routes[key] != nil {
				continue
			}
			q, err := openQueue(filepath.Join(r.state, s.Name(), slot.Name()), r.limit, Source{
				Service: s.Name(), Workload: "app", Instance: r.container, Slot: slot.Name(),
			})
			if err != nil {
				return err
			}
			q.hold = r.window > 0
			if err = q.seal(); err != nil {
				return err
			}
			r.routes[key] = q
			delivery := newSender(r.endpoint, filepath.Join(r.credentials, key), r.socket)
			r.wg.Go(func() { delivery.run(r.ctx, q) })
			if q.hold {
				r.wg.Go(func() { periodic(r.ctx, r.window, "batches of "+key, q.seal) })
			}
		}
	}
	return nil
}

func (r *router) route(service, slot string) *queue {
	key := service + "/" + slot
	if q := r.routes[key]; q != nil {
		return q
	}
	if time.Since(r.scanned) > 30*time.Second {
		if err := r.scan(); err != nil {
			log.Printf("router credentials: %v", err)
		}
	}
	return r.routes[key]
}

func (r *router) cursorFile() string { return filepath.Join(r.state, "cursor") }

// saveCursor records the last line handled. A line queued just before a
// crash may be queued again; the journal is never skipped.
func (r *router) saveCursor(cursor string) error {
	tmp := r.cursorFile() + ".new"
	if err := os.WriteFile(tmp, []byte(cursor), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, r.cursorFile())
}

func (r *router) follow() {
	for r.ctx.Err() == nil {
		err := r.read()
		if r.ctx.Err() != nil {
			return
		}
		log.Printf("retrying router journal: %v", err)
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (r *router) read() error {
	args := []string{"--follow", "--no-pager", "--output=json", "--output-fields=MESSAGE", "CONTAINER_NAME=" + r.container}
	if b, err := os.ReadFile(r.cursorFile()); err == nil && len(b) > 0 {
		args = append(args, "--after-cursor", string(b), "--lines=all")
	} else {
		args = append(args, "--lines=0")
	}
	child, cancel := context.WithCancel(r.ctx)
	defer cancel()
	cmd := exec.CommandContext(child, "journalctl", args...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	scan := bufio.NewScanner(pipe)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	for scan.Scan() {
		var entry struct {
			Cursor   string          `json:"__CURSOR"`
			Message  json.RawMessage `json:"MESSAGE"`
			Realtime string          `json:"__REALTIME_TIMESTAMP"`
		}
		if err = json.Unmarshal(scan.Bytes(), &entry); err != nil {
			return err
		}
		if entry.Cursor == "" {
			return fmt.Errorf("missing journal cursor")
		}
		var line string
		if len(entry.Message) > 0 && entry.Message[0] == '[' {
			var data []byte
			if err = json.Unmarshal(entry.Message, &data); err != nil {
				return err
			}
			line = string(data)
		} else if err = json.Unmarshal(entry.Message, &line); err != nil {
			return err
		}
		line = strings.TrimSpace(line)
		if len(line) > 64<<10 {
			line = line[:64<<10]
		}
		if service, slot, ok := backendOf(line); ok {
			if q := r.route(service, slot); q != nil {
				at := time.Now().UTC()
				if us, err := strconv.ParseInt(entry.Realtime, 10, 64); err == nil {
					at = time.UnixMicro(us).UTC()
				}
				payload, _ := json.Marshal([]journalLine{{at, line}})
				for {
					err = q.add("access", payload, nil)
					if !errors.Is(err, errFull) {
						break
					}
					select {
					case <-r.ctx.Done():
						return r.ctx.Err()
					case <-time.After(time.Second):
					}
				}
				if err != nil {
					return err
				}
			}
		}
		if err = r.saveCursor(entry.Cursor); err != nil {
			return err
		}
	}
	if err = scan.Err(); err != nil {
		return err
	}
	return fmt.Errorf("journal stream closed")
}

// runRouter follows the router's log until the context ends. Batches still
// queued stay on disk and are sent on the next start.
func runRouter(ctx context.Context, c routerConfig) error {
	if err := os.MkdirAll(c.state, 0700); err != nil {
		return err
	}
	var wg sync.WaitGroup
	r := &router{routerConfig: c, ctx: ctx, wg: &wg, routes: map[string]*queue{}}
	defer func() {
		wg.Wait()
		for _, q := range r.routes {
			_ = q.seal()
			q.db.Close()
		}
	}()
	if err := r.scan(); err != nil {
		return err
	}
	r.follow()
	return nil
}

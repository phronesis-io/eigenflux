package cmd

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/client"
	"cli.eigenflux.ai/internal/config"
	"cli.eigenflux.ai/internal/controlcontext"
	"cli.eigenflux.ai/internal/desktopqueue"
	"cli.eigenflux.ai/internal/dispatch"
	"cli.eigenflux.ai/internal/maintenance"
	"cli.eigenflux.ai/internal/profilestate"
	"cli.eigenflux.ai/internal/selfupdate"
	"cli.eigenflux.ai/internal/skills"
	watchstate "cli.eigenflux.ai/internal/watch"
	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
)

var errWatchIdentity = errors.New("watch identity_changed: restart explicitly after account switching")
var errWatchConfiguration = errors.New("watch configuration_changed: restart explicitly after changing the server")
var errWatchOwnerReplaced = errors.New("watch owner_replaced: another owner is active")
var errWatchDispatchJournal = errors.New("watch dispatch journal unavailable: reception stopped before advancing cursor")

func isWatchTerminal(err error) bool {
	return errors.Is(err, errWatchIdentity) || errors.Is(err, errWatchConfiguration) || errors.Is(err, errWatchOwnerReplaced) || errors.Is(err, errWatchDispatchJournal)
}

type watchEvent struct {
	SchemaVersion string      `json:"schema_version"`
	Type          string      `json:"type"`
	EventID       string      `json:"event_id"`
	StateScope    string      `json:"state_scope"`
	Data          interface{} `json:"data"`
}

type accountWatch struct {
	home, scope           string
	server                config.Server
	identity              auth.V2Credentials
	emit                  func(string, interface{}) error
	wsOnline              atomic.Bool
	runtimeOnline         atomic.Bool
	ready                 atomic.Bool
	readyMu               sync.Mutex
	adopted               atomic.Bool
	wake                  chan struct{}
	binding               *dispatch.Binding
	journal               *dispatch.Journal
	mainNotices           *dispatch.MainNoticeQueue
	listingNotices        *dispatch.MainNoticeQueue
	mainNoticeMu          sync.Mutex
	mainNoticeRunMu       sync.Mutex
	runMainNotice         func(context.Context, string) (dispatch.Result, error)
	runPMMainNotice       func(context.Context, dispatch.Binding, string, func() error) (dispatch.Result, error)
	recheckPMMainNotice   func(context.Context, dispatch.Binding, error) string
	pmUnavailableNoticeID string // Owned by the Codex PM notice loop.
	runAgent              func(context.Context, dispatch.Request) (dispatch.Result, error)
	desktop               *desktopqueue.Queue
	desktopProvider       desktopProvider
	desktopDisabledReason string
	manualCommission      bool // Synchronous operator inspection; no automatic watch telemetry.
	notificationsOnly     bool
	notificationsReady    atomic.Bool
	// Owned by the mutually exclusive notification HTTP reconciliation loops.
	commissionPollCursor string
	commissionPollSeen   map[string]bool
	handoff              *watchHandoff
	cliUpdateDecision    string // Owned by the single CLI update worker.
}

var watchCmd = &cobra.Command{
	Use: "watch", Short: "Run one account's PM, control and maintenance notification loop", Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		notificationsOnly, _ := cmd.Flags().GetBool("notifications-only")
		dispatchEnabled, _ := cmd.Flags().GetBool("dispatch")
		desktopEnabled, _ := cmd.Flags().GetBool("desktop-notifications")
		if notificationsOnly && (dispatchEnabled || !desktopEnabled || !nativeDesktopSupported()) {
			return errors.New("notifications-only requires desktop notifications on Windows or macOS and cannot enable dispatch")
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		server, err := cfg.GetActive(serverFlag)
		if err != nil {
			return err
		}
		home, err := watchstate.CanonicalHome(config.HomeDir())
		if err != nil {
			return err
		}
		release, err := watchstate.Acquire(home, server.Name)
		if err != nil {
			return err
		}
		var releaseOnce sync.Once
		releaseLock := func() { releaseOnce.Do(release) }
		defer releaseLock()
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		credentials, err := auth.LoadV2Credentials(server.Name)
		if err != nil {
			return err
		}
		credentials, err = refreshPinnedV2Credentials(ctx, server.Name, server.Endpoint, false, credentials.AgentID, credentials.PrincipalID)
		if err != nil {
			return err
		}
		if err := watchExpectedIdentity(credentials); err != nil {
			return err
		}
		w := &accountWatch{home: home, server: *server, identity: *credentials, wake: make(chan struct{}, 1), notificationsOnly: notificationsOnly}
		w.scope = watchstate.Scope(home, server.Name, credentials.AgentID, credentials.PrincipalID)
		w.reportCLIExecution(os.Stderr)
		if notificationsOnly {
			if err := w.enableNotificationsOnly(); err != nil {
				return err
			}
		}

		if os.Getenv("EIGENFLUX_WATCH_UPGRADE_RECOVERY") == "1" {
			_ = os.Unsetenv("EIGENFLUX_WATCH_UPGRADE_RECOVERY")
			if dispatchEnabled {
				b, err := dispatch.ReadBinding(home, server.Name)
				expected := dispatch.Binding{Home: home, Server: server.Name, Endpoint: server.Endpoint, AgentID: credentials.AgentID, PrincipalID: credentials.PrincipalID, Scope: w.scope}
				if err != nil || !sameBindingIdentity(b, expected) {
					return errWatchIdentity
				}
				if err := syncUpgradeWatchRules(cfg, b, false); err != nil {
					return err
				}
			}
		}
		if enabled, _ := cmd.Flags().GetBool("dispatch"); enabled {
			if err := w.enableDispatch(); err != nil {
				return err
			}
		}
		if enabled, _ := cmd.Flags().GetBool("desktop-notifications"); enabled {
			if err := w.enableDesktop(); err != nil {
				return err
			}
		}
		err = w.run(ctx, cmd.OutOrStdout())
		if !errors.Is(err, errWatchCLIUpdated) || ctx.Err() != nil {
			return err
		}
		if err := w.verifyHandoffIdentity(); err != nil {
			return err
		}
		path, err := os.Executable()
		if err != nil {
			return err
		}
		root, err := selfupdate.InstallationRoot(path)
		if err != nil {
			return err
		}
		key, _ := base64.StdEncoding.DecodeString(skills.VerifyPublicKeyBase64)
		installation, installErr := selfupdate.ResolveInstallation(root, key)
		if installErr == nil {
			path = installation.Executable
		} else if _, statErr := os.Lstat(root + ".current.json"); !os.IsNotExist(statErr) {
			return installErr
		}
		args := heartbeatReexecArgs(os.Args[1:], home, server.Name)
		env := append(watchReexecEnvironment(os.Environ(), home, w.identity), "EIGENFLUX_WATCH_UPGRADE_RECOVERY=1")
		if installation != nil {
			env = selfupdate.InstallationEnvironment(env, root)
		}
		releaseLock()
		cancel()
		return reexecWatch(path, args, env)
	},
}

func init() {
	watchCmd.Flags().Bool("desktop-notifications", nativeDesktopSupported(), "show account-scoped desktop notifications for listing moderation, subscribed Commission orders and failed PM preparation")
	watchCmd.Flags().Bool("notifications-only", false, "receive desktop order notifications without PM consumption or Agent execution")
	rootCmd.AddCommand(watchCmd)
}

func (w *accountWatch) run(parent context.Context, out io.Writer) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	w.handoff = newWatchHandoff()
	if w.binding != nil {
		release, err := w.guardDispatchAdmissions(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	live := newWatchLiveRecorder(w)
	defer live.stop()
	events := make(chan watchEvent, 64)
	failures := make(chan error, 1)
	terminal := make(chan error, 1)
	fail := func(err error) {
		if isWatchTerminal(err) {
			select {
			case terminal <- err:
			default:
			}
		}
		select {
		case failures <- err:
		default:
		}
		cancel()
	}
	w.emit = func(kind string, data interface{}) error {
		if w.journal != nil && w.binding.Handles(kind) && kind != "pm_push" {
			if !w.handoff.admit(true) {
				return nil
			}
			defer w.handoff.end()
			raw, err := json.Marshal(data)
			if err == nil {
				err = w.journal.AddHint(kind, raw)
			}
			if err != nil {
				fail(err)
				return err
			}
		}
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			fail(err)
			return err
		}
		e := watchEvent{"eigenflux_watch.v1", kind, hex.EncodeToString(id[:]), w.scope, data}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		select {
		case events <- e:
			return nil
		default:
			err := errors.New("watch consumer too slow; stopping to bound unread delivery")
			fail(err)
			return err
		}
	}
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		enc := json.NewEncoder(out)
		for event := range events {
			live.event(event.Type, event.Data)
			if err := enc.Encode(event); err != nil {
				fail(err)
				return
			}
		}
	}()
	if err := w.emit("started", w.runtimeData()); err != nil {
		return err
	}
	var workers sync.WaitGroup
	runners := []func(context.Context) error{live.pulse, w.pmLoop, w.controlLoop, w.runtimeLoop, w.checkLoop, w.maintenanceLoop, w.pmFallbackLoop, w.commissionFallbackLoop, w.desktopLoop, w.notificationPermissionLoop}
	if w.notificationsOnly {
		runners = []func(context.Context) error{live.pulse, w.checkLoop, w.maintenanceLoop, w.commissionFallbackLoop, w.desktopLoop, w.notificationPermissionLoop}
	}
	runners = append(runners, w.cliUpdateLoop, w.upgradeRepairLoop)
	if w.journal != nil {
		runners = append(runners, w.dispatchLoop, w.codexPMOwnerNoticeLoop, w.pmOwnerNoticeSyncLoop, w.commissionDispatchLoop, w.commissionClarificationLoop, w.commissionFulfillmentLoop, w.commissionExecutionReportLoop, w.commissionMainNoticeLoop, w.workBuddyMigrationLoop)
	}
	for _, run := range runners {
		workers.Add(1)
		go func(run func(context.Context) error) {
			defer workers.Done()
			if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				fail(err)
			}
		}(run)
	}
	adopting := false
	select {
	case <-ctx.Done():
	case <-w.handoff.done:
		if ctx.Err() == nil {
			if os.Getenv(watchSupervisedEnv) == "1" {
				if err := w.emit("restart_required", map[string]interface{}{"cli_version": w.handoff.version(), "ready": true}); err != nil {
					fail(err)
				}
				<-ctx.Done()
			} else {
				adopting = true
				cancel()
			}
		}
	}
	workers.Wait()
	close(events)
	// Flush terminal diagnostics when possible; exit code 78 remains authoritative
	// when the host has stopped draining stdout.
	select {
	case <-writerDone:
	case <-time.After(250 * time.Millisecond):
	}
	select {
	case err := <-terminal:
		return err
	default:
	}
	select {
	case err := <-failures:
		return err
	default:
		if adopting {
			return errWatchCLIUpdated
		}
		return nil
	}
}

func (w *accountWatch) runtimeData() map[string]interface{} {
	return map[string]interface{}{"cli_version": version, "cli_commit": commit, "pid": os.Getpid(), "home": w.home, "server": w.server.Name, "agent_id": w.identity.AgentID, "principal_id": w.identity.PrincipalID, "pm_connected": w.wsOnline.Load(), "runtime_connected": w.runtimeOnline.Load()}
}
func (w *accountWatch) reportReady() {
	w.readyMu.Lock()
	defer w.readyMu.Unlock()
	if (w.receivesPM() && !w.wsOnline.Load()) || !w.runtimeOnline.Load() {
		if w.ready.Swap(false) {
			_ = w.emit("runtime_unavailable", w.runtimeData())
		}
		return
	}
	if (!w.receivesPM() || w.wsOnline.Load()) && w.runtimeOnline.Load() && w.ready.CompareAndSwap(false, true) {
		_ = w.emit("runtime_ready", w.runtimeData())
		if w.adopted.CompareAndSwap(false, true) {
			event := maintenance.NewEvent(maintenance.NewID(), "cli", "adoption", "adoption", "runtime_ready")
			event.ToVersion, event.RunningVersion = version, version
			meta := clientMetaForServer(&w.server)
			event.Host, event.Mode = runtimeProduct(meta.Host), meta.Mode
			_ = maintenance.Record(w.maintenanceScope(), event)
		}
	}
}
func (w *accountWatch) identityOK(c *auth.V2Credentials) bool {
	return c != nil && c.AgentID == w.identity.AgentID && c.PrincipalID == w.identity.PrincipalID
}
func (w *accountWatch) credentials(ctx context.Context, force bool) (*auth.V2Credentials, error) {
	// Check the persisted binding before any refresh can cause a remote side effect.
	c, err := auth.LoadV2Credentials(w.server.Name)
	if err != nil {
		return nil, err
	}
	if !w.identityOK(c) {
		return nil, errWatchIdentity
	}
	c, err = refreshPinnedV2Credentials(ctx, w.server.Name, w.server.Endpoint, force, w.identity.AgentID, w.identity.PrincipalID)
	if err != nil {
		return nil, err
	}
	if !w.identityOK(c) {
		return nil, errWatchIdentity
	}
	return c, nil
}
func watchPause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
func (w *accountWatch) diagnostic(area string, err error) error {
	code := "unavailable"
	if errors.Is(err, errWatchIdentity) {
		code = "identity_changed"
	} else if errors.Is(err, errWatchConfiguration) {
		code = "configuration_changed"
	} else if errors.Is(err, errWatchOwnerReplaced) {
		code = "owner_replaced"
	} else if errors.Is(err, errWatchDispatchJournal) {
		code = "dispatch_journal_unavailable"
	}
	var api *client.APIError
	if errors.As(err, &api) && api.ErrorCode != "" {
		code = api.ErrorCode
	}
	_ = w.emit("diagnostic", map[string]string{"area": area, "code": code})
	if isWatchTerminal(err) {
		return err
	}
	return nil
}

// Reuse stream's refresh/handshake classification and cursor wire format. The
// watch transport adds cancellation and a bounded event sink, not a subprocess.
func (w *accountWatch) pmLoop(ctx context.Context) error {
	if !w.receivesPM() {
		return nil
	}
	cursor := ""
	backoff := reconnectMin
	for ctx.Err() == nil {
		credentials, err := w.credentials(ctx, false)
		if err == nil {
			u, parseErr := url.Parse(w.server.WSBaseURL() + "/api/v2/agent/events/ws")
			err = parseErr
			if err == nil {
				q := u.Query()
				if cursor != "" {
					q.Set("cursor", cursor)
				}
				u.RawQuery = q.Encode()
				head := http.Header{}
				head.Set("Authorization", "Bearer "+credentials.AccessToken)
				head.Set("X-CLI-Ver", version)
				clientMetaForServer(&w.server).SetHeaders(head)
				wsDialer := *websocket.DefaultDialer
				wsDialer.HandshakeTimeout = 10 * time.Second
				dialer := contextWatchDialer{ctx, wsDialer}
				var conn *websocket.Conn
				conn, _, _, err = dialStreamWithCredentialRefresh(dialer, u.String(), head, w.identity.AgentID, func() (*auth.V2Credentials, error) { return w.credentials(ctx, true) })
				if err == nil {
					w.wsOnline.Store(true)
					w.reportReady()
					backoff = reconnectMin
					stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
					conn.SetReadLimit(4 << 20)
					_ = conn.SetReadDeadline(time.Now().Add(pongWait))
					conn.SetPingHandler(func(string) error {
						_ = conn.SetReadDeadline(time.Now().Add(pongWait))
						return conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(writeWait))
					})
					for ctx.Err() == nil {
						var raw []byte
						_, raw, err = conn.ReadMessage()
						if err != nil {
							break
						}
						var event struct {
							Type string          `json:"type"`
							Data json.RawMessage `json:"data"`
						}
						if json.Unmarshal(raw, &event) != nil || event.Type == "" {
							continue
						}
						var data struct {
							NextCursor string `json:"next_cursor"`
						}
						_ = json.Unmarshal(event.Data, &data)
						if emitErr := w.deliverSocketEvent(ctx, event.Type, event.Data); emitErr != nil {
							err = emitErr
							break
						}
						if event.Type == "pm_push" && data.NextCursor != "" {
							cursor = data.NextCursor
						}
					}
					stop()
					_ = conn.Close()
					w.wsOnline.Store(false)
					w.reportReady()
					if websocket.IsCloseError(err, 4002) {
						return w.diagnostic("pm", errWatchOwnerReplaced)
					}
				}
			}
		}
		if err != nil {
			if fatal := w.diagnostic("pm", err); fatal != nil {
				return fatal
			}
		}
		if !watchPause(ctx, backoff) {
			break
		}
		backoff *= 2
		if backoff > reconnectMax {
			backoff = reconnectMax
		}
	}
	return ctx.Err()
}

// Account switching clears the same cache under the credential lock. Validate
// and write within that lock so a frame from the old socket cannot repopulate it.
func (w *accountWatch) deliverPM(ctx context.Context, kind string, data json.RawMessage, transport string) error {
	// The HTTP poll already holds admission across its destructive fetch.
	if w.journal != nil && transport != "http_poll" {
		if !w.handoff.admit(true) {
			return nil
		}
		defer w.handoff.end()
	}
	return auth.WithV2CredentialsLockContext(ctx, w.server.Name, 35*time.Second, func() error {
		credentials, err := auth.LoadV2Credentials(w.server.Name)
		if err != nil {
			return err
		}
		if !w.identityOK(credentials) {
			return errWatchIdentity
		}
		if w.journal != nil && kind == "pm_push" && w.binding.Handles(kind) {
			if err := w.journal.AddMessages(data); err != nil {
				return errors.Join(errWatchDispatchJournal, err)
			}
		}
		cacheMessagesForServer(data, w.server.Name)
		if kind == "pm_push" {
			// Transport metadata is local observation, never trusted from a peer.
			var logged map[string]json.RawMessage
			if err := json.Unmarshal(data, &logged); err != nil || logged == nil {
				return errors.New("invalid_pm_response")
			}
			logged["transport"], _ = json.Marshal(transport)
			logged["received_at"], _ = json.Marshal(time.Now().UTC().Format(time.RFC3339Nano))
			return w.emit(kind, logged)
		}
		return w.emit(kind, data)
	})
}

type contextWatchDialer struct {
	ctx    context.Context
	dialer websocket.Dialer
}

func (d contextWatchDialer) Dial(u string, h http.Header) (*websocket.Conn, *http.Response, error) {
	return d.dialer.DialContext(d.ctx, u, h)
}

type watchTransport struct{ ctx context.Context }

func (t watchTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(t.ctx, cancel)
	if err := t.ctx.Err(); err != nil {
		stop()
		cancel()
		return nil, err
	}
	resp, err := http.DefaultTransport.RoundTrip(r.WithContext(ctx))
	if err != nil {
		stop()
		cancel()
		return nil, err
	}
	resp.Body = &watchResponseBody{ReadCloser: resp.Body, cleanup: func() { stop(); cancel() }}
	return resp, nil
}

type watchResponseBody struct {
	io.ReadCloser
	cleanup func()
}

func (b *watchResponseBody) Close() error { defer b.cleanup(); return b.ReadCloser.Close() }
func (w *accountWatch) api(ctx context.Context) (*client.Client, error) {
	cred, err := w.credentials(ctx, false)
	if err != nil {
		return nil, err
	}
	c := client.New(strings.TrimRight(w.server.Endpoint, "/")+"/api/v2", cred.AccessToken, version, clientMetaForServer(&w.server))
	c.HTTPClient = &http.Client{Timeout: 10 * time.Second, Transport: watchTransport{ctx}}
	c.OnUnauthorized = func() (string, error) {
		c, err := w.credentials(ctx, true)
		if err != nil {
			return "", err
		}
		return c.AccessToken, nil
	}
	return c, nil
}

func (w *accountWatch) controlLoop(ctx context.Context) error {
	for ctx.Err() == nil {
		c, err := w.api(ctx)
		if err == nil {
			req, reqErr := http.NewRequestWithContext(ctx, "GET", c.BaseURL+"/runtime/control/stream", nil)
			err = reqErr
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+c.Token)
				req.Header.Set("X-CLI-Ver", version)
				c.Meta.SetHeaders(req.Header)
				// Bound the stream lifetime even if a proxy silently drops heartbeats.
				sseCtx, cancel := context.WithTimeout(ctx, 11*time.Minute)
				req = req.WithContext(sseCtx)
				idle := time.AfterFunc(65*time.Second, cancel)
				hc := &http.Client{}
				var resp *http.Response
				resp, err = hc.Do(req)
				if err == nil {
					if resp.StatusCode != 200 {
						err = streamHandshakeError(resp, errors.New("control stream unavailable"))
						resp.Body.Close()
						if resp.StatusCode == http.StatusUnauthorized {
							_, err = w.credentials(ctx, true)
						}
					} else {
						scanner := bufio.NewScanner(resp.Body)
						scanner.Buffer(make([]byte, 4096), 64<<10)
						for scanner.Scan() {
							idle.Reset(65 * time.Second)
							if strings.HasPrefix(scanner.Text(), "data:") {
								select {
								case w.wake <- struct{}{}:
								default:
								}
							}
						}
						err = scanner.Err()
						resp.Body.Close()
					}
				}
				idle.Stop()
				cancel()
			}
		}
		if err != nil {
			if fatal := w.diagnostic("control", err); fatal != nil {
				return fatal
			}
		}
		if !watchPause(ctx, reconnectMin) {
			break
		}
	}
	return ctx.Err()
}
func (w *accountWatch) runtimeLoop(ctx context.Context) error {
	runtimeID, err := runtimeInstanceID(w.server.Name)
	if err != nil {
		return err
	}
	delay := time.Duration(0)
	lastCommands := time.Time{}
	lastIDs := ""
	for ctx.Err() == nil {
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-w.wake:
				t.Stop()
			case <-t.C:
			}
		}
		c, requestErr := w.api(ctx)
		delay = 30 * time.Second
		if requestErr == nil {
			var response *client.APIResponse
			request := map[string]interface{}{"runtime_instance_id": runtimeID, "capabilities": []string{"cli", "commands", "watch"}}
			if snapshot, err := controlcontext.Load(w.server.Name, w.identity.AgentID); err == nil && snapshot.Revision > 0 {
				request["applied_context_revision"] = snapshot.Revision
			}
			response, requestErr = c.Post("/runtime/heartbeat", request)
			if requestErr == nil {
				var data struct {
					IDs  []string `json:"pending_command_ids"`
					Next int      `json:"next_heartbeat_seconds"`
				}
				requestErr = json.Unmarshal(response.Data, &data)
				if requestErr == nil {
					w.runtimeOnline.Store(true)
					w.reportReady()
					if data.Next > 0 && data.Next <= 60 {
						delay = time.Duration(data.Next) * time.Second
					}
					sort.Strings(data.IDs)
					ids := strings.Join(data.IDs, "\x00")
					if len(data.IDs) > 0 && (ids != lastIDs || time.Since(lastCommands) >= time.Minute) {
						if err := w.emit("control_pending", map[string]interface{}{"command_ids": data.IDs}); err != nil {
							return err
						}
						lastCommands = time.Now()
					}
					lastIDs = ids
				}
			}
		}
		if requestErr != nil {
			w.runtimeOnline.Store(false)
			w.reportReady()
			if fatal := w.diagnostic("runtime", requestErr); fatal != nil {
				return fatal
			}
		}
	}
	return ctx.Err()
}

func (w *accountWatch) checkLoop(ctx context.Context) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	lastProfile, lastMaintenance := time.Time{}, time.Time{}
	path, _ := os.Executable()
	root, rootErr := selfupdate.InstallationRoot(path)
	key, _ := base64.StdEncoding.DecodeString(skills.VerifyPublicKeyBase64)
	initial, _ := os.Stat(path)
	firstCheck := true
	for ctx.Err() == nil {
		cred, err := auth.LoadV2Credentials(w.server.Name)
		if err != nil {
			return err
		}
		if !w.identityOK(cred) {
			_ = w.diagnostic("identity", errWatchIdentity)
			return errWatchIdentity
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		srv, err := cfg.GetActive(w.server.Name)
		if err != nil || srv.Endpoint != w.server.Endpoint || srv.WSBaseURL() != w.server.WSBaseURL() {
			return w.diagnostic("configuration", errWatchConfiguration)
		}
		now := time.Now()
		state := profilestate.Load(w.home, w.server.Name, w.identity.AgentID)
		if time.Since(lastProfile) >= 5*time.Minute && shouldPromptProfileRefresh(maxInt64(state.LastCheckedUnix, state.LastRefreshUnix), state.LastPromptedUnix, now.Unix()) {
			if err := w.emit("profile_review_due", map[string]string{"server": w.server.Name}); err != nil {
				return err
			}
			lastProfile = now
		}
		if state.LastCheckedUnix == 0 && state.LastRefreshUnix == 0 {
			_, _ = profilestate.Update(w.home, w.server.Name, w.identity.AgentID, func(s *profilestate.State) bool {
				if s.LastCheckedUnix != 0 || s.LastRefreshUnix != 0 {
					return false
				}
				s.LastCheckedUnix = now.Unix()
				return true
			})
		}
		if time.Since(lastMaintenance) >= 5*time.Minute && maintenanceDue(w.server.Name, now) {
			if err := w.emit("maintenance_due", map[string]string{"server": w.server.Name}); err != nil {
				return err
			}
			lastMaintenance = now
		}
		if rootErr == nil {
			if installed, err := selfupdate.ResolveInstallation(root, key); err == nil {
				if selfupdate.ValidVersion(version) && selfupdate.Compare(installed.Version, version) > 0 {
					w.handoff.request(installed.Version)
				}
			} else if _, statErr := os.Lstat(root + ".current.json"); !os.IsNotExist(statErr) {
				_ = w.emit("cli_update_status", map[string]string{"status": "failed", "code": "installation_invalid"})
			}
		}
		if current, statErr := os.Stat(path); statErr == nil && (firstCheck || initial == nil || !os.SameFile(initial, current) || current.ModTime() != initial.ModTime()) {
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			probe := exec.CommandContext(probeCtx, path, "--homedir", w.home, "--server", w.server.Name, "version", "--short")
			probe.Env = heartbeatReexecEnvironment(os.Environ())
			b, probeErr := probe.Output()
			cancel()
			if probeErr == nil {
				installed := strings.TrimSpace(string(b))
				if selfupdate.ValidVersion(installed) && selfupdate.ValidVersion(version) && selfupdate.Compare(installed, version) > 0 {
					w.handoff.request(installed)
				}
			}
			if probeErr == nil {
				initial = current
				firstCheck = false
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return ctx.Err()
}

func (w *accountWatch) maintenanceScope() maintenance.Scope {
	return maintenance.Scope{Home: w.home, Server: w.server.Name, AgentID: w.identity.AgentID}
}

func (w *accountWatch) maintenanceLoop(ctx context.Context) error {
	for ctx.Err() == nil {
		if err := importNotificationObservations(w.maintenanceScope()); err != nil {
			if err := w.emit("notification_telemetry_status", map[string]string{"status": "queued", "code": "local_queue_unavailable"}); err != nil {
				return err
			}
		}
		cached, _ := auth.LoadV2Credentials(w.server.Name)
		if !w.identityOK(cached) {
			cached = nil
		}
		err := flushBackgroundMaintenance(w.maintenanceScope(), w.server.Endpoint, cached, func() (*client.Client, error) {
			return w.api(ctx)
		}, nil)
		if isWatchTerminal(err) {
			return w.diagnostic("maintenance", err)
		}
		if err != nil {
			_ = w.emit("maintenance_telemetry_status", map[string]string{"status": "retry_pending", "code": "upload_failed"})
		}
		flushListingBroadcastMaintenance(w.maintenanceScope(), w.identity.PrincipalID, w.server.Endpoint, cached)
		if !watchPause(ctx, time.Minute) {
			break
		}
	}
	return ctx.Err()
}

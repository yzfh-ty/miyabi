package embyproxy

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/emby"
)

type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

type fakeListener struct {
	addr   fakeAddr
	closed chan struct{}
}

func newFakeListener(addr string) *fakeListener {
	return &fakeListener{addr: fakeAddr(addr), closed: make(chan struct{})}
}

func (l *fakeListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

func (l *fakeListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}

func (l *fakeListener) Addr() net.Addr { return l.addr }

func TestManagerLifecyclePersistsAndHotRebinds(t *testing.T) {
	store, err := database.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var listens []string
	failAddr := ":9999"
	listenFn := func(_, addr string) (net.Listener, error) {
		listens = append(listens, addr)
		if addr == failAddr {
			return nil, errors.New("address already in use")
		}
		return newFakeListener(addr), nil
	}

	mgr, err := NewManager(t.Context(), ManagerOptions{
		DB:         store.Client,
		MainListen: ":8080",
		EmbyConfig: func(context.Context) (emby.Config, error) {
			return emby.Config{ServerURL: "http://emby.local:8096", APIKey: "emby-key"}, nil
		},
		ListenFunc: listenFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	mgr.Start(t.Context())
	st, err := mgr.Status(t.Context())
	if err != nil || st.Enabled || st.Running || st.Listen != ":8091" || st.EffectiveServerURL != "http://emby.local:8096" {
		t.Fatalf("initial status = %+v, %v", st, err)
	}

	// Enabling starts listening immediately using the reused Emby URL.
	st, err = mgr.Update(t.Context(), Settings{Enabled: true, Listen: ":8091"})
	if err != nil || !st.Running || st.ListenAddress != ":8091" {
		t.Fatalf("enable status = %+v, %v", st, err)
	}

	// Rebinding to a new port stops old listener and binds new one.
	st, err = mgr.Update(t.Context(), Settings{
		Enabled:     true,
		Listen:      ":8092",
		ServerURL:   "http://override.local:8096/",
		ForceDirect: boolPtr(false),
	})
	if err != nil || !st.Running || st.ListenAddress != ":8092" || st.EffectiveServerURL != "http://override.local:8096" {
		t.Fatalf("rebind status = %+v, %v", st, err)
	}
	if beh := mgr.behavior(); beh.ForceDirect || !beh.DisableCORS {
		t.Fatalf("unexpected behavior flags: %+v", beh)
	}

	// Rejecting listen equal to main server listen.
	if _, err := mgr.Update(t.Context(), Settings{Enabled: true, Listen: ":8080"}); err == nil {
		t.Fatal("accepted listen address matching main listen")
	}

	// Bind failure while already running must preserve the healthy previous
	// listener and persisted settings instead of tearing them down.
	if _, err := mgr.Update(t.Context(), Settings{Enabled: true, Listen: failAddr}); err == nil {
		t.Fatal("bind failure was ignored")
	}
	st, _ = mgr.Status(t.Context())
	if !st.Running || st.Listen != ":8092" || st.ListenAddress != ":8092" {
		t.Fatalf("failed rebind disrupted healthy running proxy: %+v", st)
	}

	// Disabling clears running state cleanly.
	st, err = mgr.Update(t.Context(), Settings{Enabled: false, Listen: ":8092"})
	if err != nil || st.Running || st.Enabled {
		t.Fatalf("disable status = %+v, %v", st, err)
	}

	// Bind failure when stopped records LastError and leaves proxy stopped.
	if _, err := mgr.Update(t.Context(), Settings{Enabled: true, Listen: failAddr}); err == nil {
		t.Fatal("bind failure from stopped state was ignored")
	}
	st, _ = mgr.Status(t.Context())
	if st.Running || st.LastError == "" {
		t.Fatalf("expected stopped with last_error after failed start: %+v", st)
	}

	// Reloading from DB restores persisted listen address.
	reloaded, err := NewManager(t.Context(), ManagerOptions{
		DB:         store.Client,
		MainListen: ":8080",
		EnvListen:  ":8095", // DB setting takes precedence once saved.
		ListenFunc: listenFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	restored, _ := reloaded.Status(t.Context())
	if restored.Enabled || restored.Listen != ":8092" {
		t.Fatalf("persisted setting not restored: %+v", restored)
	}
}

func TestManagerReadsAndValidatesEnvListen(t *testing.T) {
	t.Setenv("MIYABI_EMBY_PROXY_LISTEN", " :8095 ")
	mgr, err := NewManager(t.Context(), ManagerOptions{MainListen: ":8080"})
	if err != nil {
		t.Fatalf("valid env listen failed: %v", err)
	}
	defer mgr.Close()
	st, _ := mgr.Status(t.Context())
	if !st.Enabled || st.Listen != ":8095" {
		t.Fatalf("env listen status = %+v", st)
	}

	t.Setenv("MIYABI_EMBY_PROXY_LISTEN", "not-a-listen-addr")
	if _, err := NewManager(t.Context(), ManagerOptions{MainListen: ":8080"}); err == nil {
		t.Fatal("invalid MIYABI_EMBY_PROXY_LISTEN was accepted")
	}

	t.Setenv("MIYABI_EMBY_PROXY_LISTEN", ":8080")
	if _, err := NewManager(t.Context(), ManagerOptions{MainListen: ":8080"}); err == nil {
		t.Fatal("duplicate MIYABI_EMBY_PROXY_LISTEN and MainListen was accepted")
	}
}

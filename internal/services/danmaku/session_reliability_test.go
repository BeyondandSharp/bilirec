package danmaku

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
)

func TestDanmakuHostCandidatesFiltersAndFallsBack(t *testing.T) {
	got := danmakuHostCandidates([]bilibili.DanmuInfoHost{
		{Host: "", WssPort: 443},
		{Host: "   ", WssPort: 443},
		{Host: "missing-port.example", WssPort: 0},
		{Host: "too-big-port.example", WssPort: 70000},
		{Host: " ok.example ", WssPort: 8443},
	})
	want := []bilibili.DanmuInfoHost{
		{Host: "missing-port.example", WssPort: 443},
		{Host: "too-big-port.example", WssPort: 443},
		{Host: "ok.example", WssPort: 8443},
		{Host: defaultDanmakuHost, WssPort: defaultDanmakuWssPort},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("candidates = %+v, want %+v", got, want)
	}

	// The default host is not appended twice when the API already lists it.
	got = danmakuHostCandidates([]bilibili.DanmuInfoHost{
		{Host: defaultDanmakuHost, WssPort: defaultDanmakuWssPort},
	})
	if len(got) != 1 || got[0].Host != defaultDanmakuHost || got[0].WssPort != defaultDanmakuWssPort {
		t.Fatalf("default candidate duplicated or changed: %+v", got)
	}

	// Anonymous fallback: an empty host list still yields the built-in host.
	got = danmakuHostCandidates(nil)
	if len(got) != 1 || got[0].Host != defaultDanmakuHost || got[0].WssPort != defaultDanmakuWssPort {
		t.Fatalf("empty host list = %+v, want built-in default", got)
	}
}

func TestConnectHostsFallsBackToNextCandidate(t *testing.T) {
	svc := newTestService()
	sess, _ := newTestSession(svc, "jsonl")

	hosts := danmakuHostCandidates([]bilibili.DanmuInfoHost{
		{Host: "bad.example", WssPort: 443},
		{Host: "good.example", WssPort: 8443},
	})
	var attempts []string
	err := sess.connectHosts(hosts, func(host bilibili.DanmuInfoHost, transport string) error {
		attempts = append(attempts, host.Host+"/"+transport)
		if host.Host == "bad.example" {
			return errors.New("dial tcp bad.example:443: connection refused")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("connectHosts returned error despite good second candidate: %v", err)
	}
	// auto keeps the one-shot wss -> ws fallback per host before moving on.
	want := []string{"bad.example/auto", "bad.example/ws", "good.example/auto"}
	if !slices.Equal(attempts, want) {
		t.Fatalf("attempts = %v, want %v", attempts, want)
	}
}

func TestConnectHostsAutoWSFallbackSucceedsOnSameHost(t *testing.T) {
	svc := newTestService()
	sess, _ := newTestSession(svc, "jsonl")

	hosts := []bilibili.DanmuInfoHost{
		{Host: "first.example", WssPort: 443},
		{Host: "second.example", WssPort: 443},
	}
	var attempts []string
	err := sess.connectHosts(hosts, func(host bilibili.DanmuInfoHost, transport string) error {
		attempts = append(attempts, host.Host+"/"+transport)
		if transport == "auto" {
			return errors.New("tls handshake failed")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("connectHosts: %v", err)
	}
	want := []string{"first.example/auto", "first.example/ws"}
	if !slices.Equal(attempts, want) {
		t.Fatalf("attempts = %v, want %v", attempts, want)
	}
}

func TestConnectHostsAllCandidatesFailReturnsLastError(t *testing.T) {
	svc := newTestService()
	sess, _ := newTestSession(svc, "jsonl")

	hosts := danmakuHostCandidates([]bilibili.DanmuInfoHost{
		{Host: "first.example", WssPort: 443},
		{Host: "second.example", WssPort: 443},
	})
	firstErr := errors.New("boom first")
	secondErr := errors.New("boom second")
	defaultErr := errors.New("boom default")
	errByHost := map[string]error{
		"first.example":    firstErr,
		"second.example":   secondErr,
		defaultDanmakuHost: defaultErr,
	}
	var attempted []string
	err := sess.connectHosts(hosts, func(host bilibili.DanmuInfoHost, transport string) error {
		attempted = append(attempted, host.Host)
		return errByHost[host.Host]
	})
	if !errors.Is(err, defaultErr) {
		t.Fatalf("error = %v, want last candidate error %v", err, defaultErr)
	}
	want := []string{"first.example", "second.example", defaultDanmakuHost}
	if !slices.Equal(attempted, want) {
		t.Fatalf("attempted = %v, want %v", attempted, want)
	}

	// A defensive empty list must still be an error for the supervisor.
	attempted = nil
	if err := sess.connectHosts(nil, func(bilibili.DanmuInfoHost, string) error {
		attempted = append(attempted, "unexpected")
		return nil
	}); err == nil {
		t.Fatal("connectHosts(nil) = nil, want error")
	}
	if len(attempted) != 0 {
		t.Fatalf("empty host list called dial: %v", attempted)
	}
}

func TestSuperChatCommandsRegistered(t *testing.T) {
	for _, cmd := range []string{"SUPER_CHAT_MESSAGE", "SUPER_CHAT_MESSAGE_JP"} {
		if !slices.Contains(superChatCommands[:], cmd) {
			t.Fatalf("super chat commands %v missing %q", superChatCommands, cmd)
		}
	}
}

func jpSuperChatJSON() []byte {
	return []byte(strings.Replace(testSCJSON, `"cmd":"SUPER_CHAT_MESSAGE"`, `"cmd":"SUPER_CHAT_MESSAGE_JP"`, 1))
}

func TestSessionSuperChatRecordedOnce(t *testing.T) {
	sess, _ := newTestSession(newTestService(), "jsonl")
	sess.handleSuperChat([]byte(testSCJSON))
	sess.handleSuperChat([]byte(testSCJSON))
	if got := len(sess.msgCh); got != 1 {
		t.Fatalf("duplicate ordinary SC queued %d fragments, want 1", got)
	}
}

func TestSessionSuperChatJPRecorded(t *testing.T) {
	sess, _ := newTestSession(newTestService(), "jsonl")
	sess.handleSuperChat(jpSuperChatJSON())
	if got := len(sess.msgCh); got != 1 {
		t.Fatalf("JP SC queued %d fragments, want 1", got)
	}
	frag := <-sess.msgCh
	if !strings.Contains(string(frag), `"type":"super_chat"`) || !strings.Contains(string(frag), "醒目留言") {
		t.Fatalf("JP SC fragment wrong: %s", frag)
	}
}

func TestSessionSuperChatCrossCommandDedup(t *testing.T) {
	for name, raws := range map[string][][]byte{
		"ordinary then jp": {[]byte(testSCJSON), jpSuperChatJSON()},
		"jp then ordinary": {jpSuperChatJSON(), []byte(testSCJSON)},
	} {
		t.Run(name, func(t *testing.T) {
			sess, _ := newTestSession(newTestService(), "jsonl")
			for _, raw := range raws {
				sess.handleSuperChat(raw)
			}
			if got := len(sess.msgCh); got != 1 {
				t.Fatalf("cross-command duplicate SC queued %d fragments, want 1", got)
			}
		})
	}
}

func TestSessionSuperChatZeroIDNotDeduped(t *testing.T) {
	raw := []byte(strings.Replace(testSCJSON, `"id":999`, `"id":0`, 1))
	sess, _ := newTestSession(newTestService(), "jsonl")
	sess.handleSuperChat(raw)
	sess.handleSuperChat(raw)
	if got := len(sess.msgCh); got != 2 {
		t.Fatalf("SC without id queued %d fragments, want 2", got)
	}
}

func TestSessionSuperChatDisabledDropsBothCommands(t *testing.T) {
	options := defaultSessionOptions()
	options.Types.SuperChat = false
	sess := newOptionsTestSession(t, "jsonl", options)
	sess.handleSuperChat([]byte(testSCJSON))
	sess.handleSuperChat(jpSuperChatJSON())
	if got := len(sess.msgCh); got != 0 {
		t.Fatalf("disabled super chat queued %d fragments, want 0", got)
	}
}

func TestSuperChatDedupCapacityAndEviction(t *testing.T) {
	var d superChatDedup
	for i := int64(1); i <= superChatDedupCapacity; i++ {
		if !d.markIfNew(i) {
			t.Fatalf("id %d should be recorded on first sight", i)
		}
	}
	if d.markIfNew(superChatDedupCapacity) {
		t.Fatal("recent id should be deduplicated")
	}
	if !d.markIfNew(superChatDedupCapacity + 1) {
		t.Fatal("new id beyond capacity should be recorded")
	}
	if !d.markIfNew(1) {
		t.Fatal("oldest id should have been evicted by capacity overflow")
	}
	if !d.markIfNew(2) {
		t.Fatal("next oldest id should have been evicted after re-inserting id 1")
	}
	if d.markIfNew(superChatDedupCapacity + 1) {
		t.Fatal("newly inserted id should still be deduplicated")
	}
	if !d.markIfNew(0) || !d.markIfNew(0) {
		t.Fatal("missing id (0) must never be deduplicated")
	}
}

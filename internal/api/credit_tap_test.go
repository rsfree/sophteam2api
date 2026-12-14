package api

import "testing"

func TestCreditTap(t *testing.T) {
	in := make(chan []byte, 3)
	in <- []byte(`{"type":"assistant","text":"hi"}`)
	in <- []byte(`{"type":"result","total_credits":0.12,"num_turns":1}`)
	in <- []byte(`{"type":"usage","total_credits":0.2}`)
	close(in)

	tap := &creditTap{}
	n := 0
	for range tap.wrap(in) {
		n++
	}
	if n != 3 {
		t.Fatalf("事件透传数=%d，期望 3", n)
	}
	if got := tap.get(); got != 0.2 {
		t.Fatalf("credits=%v，期望最后一帧 0.2", got)
	}
}

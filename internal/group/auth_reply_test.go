package group

import (
	"testing"
	"time"
)

func TestAuthReplyDeduplicatesBeforeAndAfterDelivery(t *testing.T) {
	s, sender, _ := testService(t)
	ctx := t.Context()
	const channel = "12025550123@s.whatsapp.net"
	for _, text := range []string{"Confirmed.", "Already confirmed."} {
		if err := s.QueueAuthReply(ctx, "inbound", channel, text, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.QueueAuthReply(ctx, "old-inbound", channel, "Expired reply.", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if sent, err := s.sendAuthReply(ctx); !sent || err != nil {
		t.Fatalf("send auth reply = %v, %v", sent, err)
	}
	if exists, err := s.HasAuthReply(ctx, "inbound"); !exists || err != nil {
		t.Fatalf("reply marker after delivery = %v, %v", exists, err)
	}
	if err := s.QueueAuthReply(ctx, "inbound", channel, "Repeated reply.", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if sent, err := s.sendAuthReply(ctx); sent || err != nil {
		t.Fatalf("duplicate or expired reply was queued for delivery: %v, %v", sent, err)
	}
	if len(sender.sent) != 1 || sender.sent[0].chat != channel || sender.sent[0].text != "Confirmed." {
		t.Fatalf("unexpected replies: %+v", sender.sent)
	}
}

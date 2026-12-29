package ami

import "testing"

func TestParseParticipants(t *testing.T) {
	sample := "Response: Success\r\n" +
		"EventList: start\r\n\r\n" +
		"Event: ConfbridgeList\r\n" +
		"Conference: presenters\r\n" +
		"Channel: PJSIP/presenter1-0000001a\r\n" +
		"CallerIDNum: 2001\r\n" +
		"CallerIDName: Solomon Ato\r\n" +
		"Muted: Yes\r\n" +
		"Admin: No\r\n\r\n" +
		"Event: ConfbridgeList\r\n" +
		"Conference: presenters\r\n" +
		"Channel: PJSIP/station-0000001b\r\n" +
		"CallerIDNum: 100\r\n" +
		"CallerIDName: Salt Live Conference\r\n" +
		"Muted: No\r\n" +
		"Admin: Yes\r\n\r\n" +
		"Event: ConfbridgeListComplete\r\n" +
		"ListItems: 2\r\n\r\n"

	got := ParseParticipants(sample)
	if len(got) != 2 {
		t.Fatalf("expected 2 participants, got %d (%v)", len(got), got)
	}
	if got[0]["Channel"] != "PJSIP/presenter1-0000001a" || got[0]["Muted"] != "Yes" {
		t.Fatalf("unexpected participant[0]: %v", got[0])
	}
	if got[1]["CallerIDNum"] != "100" || got[1]["Admin"] != "Yes" {
		t.Fatalf("unexpected participant[1]: %v", got[1])
	}
}

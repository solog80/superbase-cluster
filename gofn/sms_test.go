package main

import "testing"

func TestDecodeUCS2HexIfNeeded(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain GSM-7 text untouched",
			in:   "David webare kutuwereza. Rozet gayaza",
			want: "David webare kutuwereza. Rozet gayaza",
		},
		{
			name: "numeric transaction ID untouched",
			in:   "2026122412345678",
			want: "2026122412345678",
		},
		{
			name: "short hex token untouched",
			in:   "DEADBEEF",
			want: "DEADBEEF",
		},
		{
			name: "UCS-2 with ROFL emojis (+256772904855)",
			in:   "00610062006900620069007200690020D83EDD23D83EDD23D83EDD23002E00200052006F007A0065007400200067006100790061007A00610020",
			want: "abibiri 🤣🤣🤣. Rozet gayaza ",
		},
		{
			name: "UCS-2 with backtick (+256766074626)",
			in:   "00530065006E0069006F0072002000270020007300610061006C00610020007900610020006D007500740069006D0061002000660072006F006D002000640061006D006100730063006F0060",
			want: "Senior ' saala ya mutima from damasco`",
		},
		{
			name: "UCS-2 with crying emoji (+256771248199)",
			in:   "006500740020006D00650020D83DDE2D002C00200062007500740020006D0065002000490020006C006F0076006500200079006F0075002E",
			want: "et me 😭, but me I love you.",
		},
		{
			name: "UCS-2 emoji only",
			in:   "D83DDE4FD83DDE4F",
			want: "🙏🙏",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := decodeUCS2HexIfNeeded(tc.in)
			if got != tc.want {
				t.Fatalf("decodeUCS2HexIfNeeded(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

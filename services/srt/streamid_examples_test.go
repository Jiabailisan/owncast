package srt

import (
	"testing"

	"github.com/owncast/owncast/models"
)

// The admin offline page (web/components/admin/Offline.tsx, srtStreamIdExample)
// shows one example streamid per enabled format. Each must parse to the key.
func TestOfflinePageStreamIDExamplesParse(t *testing.T) {
	cases := map[models.SRTStreamIDFormat]string{
		models.SRTStreamIDRawKey:        "STREAM_KEY",
		models.SRTStreamIDPublishPath:   "publish:/live/STREAM_KEY",
		models.SRTStreamIDAccessControl: "#!::r=live/STREAM_KEY,m=publish",
	}
	for format, streamID := range cases {
		parsed, err := ParseStreamID(streamID, []string{string(format)})
		if err != nil {
			t.Fatalf("%s example %q: %v", format, streamID, err)
		}
		if parsed.Key != "STREAM_KEY" {
			t.Fatalf("%s example %q parsed key %q", format, streamID, parsed.Key)
		}
	}
}

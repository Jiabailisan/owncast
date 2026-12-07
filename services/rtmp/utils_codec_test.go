package rtmp

import "testing"

func TestCodecGettersHandleUnexpectedTypesWithoutPanic(t *testing.T) {
	for _, bad := range []interface{}{false, true, []interface{}{}, map[string]interface{}{}, struct{}{}} {
		if got := getAudioCodec(bad); got != unknownString {
			t.Fatalf("getAudioCodec(%T) = %q, want %q", bad, got, unknownString)
		}
		if got := getVideoCodec(bad); got != unknownString {
			t.Fatalf("getVideoCodec(%T) = %q, want %q", bad, got, unknownString)
		}
	}
	if got := getAudioCodec("mp4a"); got != "mp4a" {
		t.Fatalf("getAudioCodec(string) = %q, want mp4a", got)
	}
	if got := getVideoCodec("avc1"); got != "avc1" {
		t.Fatalf("getVideoCodec(string) = %q, want avc1", got)
	}
}

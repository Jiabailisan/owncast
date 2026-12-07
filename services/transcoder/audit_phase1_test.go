package transcoder

import "testing"

func TestReconcileCudaScaleHandlesColonProfilesAndRedactArgvFlags(t *testing.T) {
	for _, profile := range []string{"high-4:2:2", "high-4:4:4", "high-10"} {
		tr := &Transcoder{codec: &NvencCodec{cudaScale: true}}
		tr.SetSourceCodec("h264")
		tr.SetSourceDetails(1920, 1080, 6000, 60, profile, "4.2")
		nv, ok := tr.codec.(*NvencCodec)
		if !ok || nv.cudaScale {
			t.Fatalf("profile %q should disable cudaScale, got %+v", profile, tr.codec)
		}
	}

	// HEVC 10-bit (main-10) remains GPU-safe while HEVC 4:2:2 disables cudaScale.
	trMain10 := &Transcoder{codec: &NvencCodec{cudaScale: true}}
	trMain10.SetSourceCodec("hevc")
	trMain10.SetSourceDetails(1920, 1080, 6000, 60, "main-10", "4.1")
	if nv, ok := trMain10.codec.(*NvencCodec); !ok || !nv.cudaScale {
		t.Fatalf("HEVC main-10 should keep cudaScale enabled, got %+v", trMain10.codec)
	}

	trHEVC422 := &Transcoder{codec: &NvencCodec{cudaScale: true}}
	trHEVC422.SetSourceCodec("hevc")
	trHEVC422.SetSourceDetails(1920, 1080, 6000, 60, "rext-4:2:2", "4.1")
	if nv, ok := trHEVC422.codec.(*NvencCodec); !ok || nv.cudaScale {
		t.Fatalf("HEVC 4:2:2 should disable cudaScale, got %+v", trHEVC422.codec)
	}

	// RedactArgv must catch --secret=val and -x264-params:v:0 followed by --token=val.
	argv := []string{"ffmpeg", "-x264-params:v:0", "--token=abc123", "--passphrase=xyz"}
	redacted := RedactArgv(argv, nil)
	if redacted[2] != "***" || redacted[3] != "***" {
		t.Fatalf("RedactArgv failed to redact --flag=value forms: %v", redacted)
	}

	// HEVC passthrough must not emit avc1 CODECS in shared master playlist.
	trHEVC := &Transcoder{codec: &Libx264Codec{}, sourceVideoCodec: "hevc", sharedH264Profile: "main"}
	if codecs := trHEVC.masterPlaylistCodecs(HLSVariant{isVideoPassthrough: true}, false); codecs != "" {
		t.Fatalf("HEVC passthrough masterPlaylistCodecs = %q, want empty", codecs)
	}
	// Unshared libx264 variant emits High profile (64) rather than shared main/baseline.
	trX264 := &Transcoder{codec: &Libx264Codec{}, sharedH264Profile: "baseline"}
	if codecs := trX264.masterPlaylistCodecs(HLSVariant{videoSize: VideoSize{Width: 1280, Height: 720}, framerate: 30}, false); codecs[:7] != "avc1.64" {
		t.Fatalf("unshared libx264 variant codecs = %q, want avc1.64...", codecs)
	}
}

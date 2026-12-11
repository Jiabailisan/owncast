/* eslint-disable max-classes-per-file */
import React, { CSSProperties, FC, useContext, useEffect, useRef, useState } from 'react';
import { useAtom, useAtomValue } from 'jotai';
import { useHotkeys } from 'react-hotkeys-hook';
import classNames from 'classnames';
import { ErrorBoundary, getErrorMessage } from 'react-error-boundary';
import { VideoJS } from '../VideoJS/VideoJS';
import { ViewerReporter, videoResolution } from '../../../utils/viewer-report';
import { VideoPoster } from '../VideoPoster/VideoPoster';
import { getLocalStorage, setLocalStorage } from '../../../utils/localStorage';
import {
  AutoplaySetting,
  autoplayModeForSetting,
  readAutoplayPreferences,
} from '../../../utils/autoplay';
import { Localization } from '../../../types/localization';
import { isVideoPlayingAtom, clockSkewAtom } from '../../stores/ClientConfigStore';
import PlaybackMetrics from '../metrics/playback';
import LatencyCompensator from '../latencyCompensator';
import { VideoSettingsServiceContext } from '../../../services/video-settings-service';
import type { VideoQuality } from '../../../services/video-settings-service';
import { ComponentError } from '../../ui/ComponentError/ComponentError';
import { Translation } from '../../ui/Translation/Translation';
import { PlayerControls } from '../PlayerControls/PlayerControls';
import {
  TransportPreference,
  StatsSnapshot,
  SparklineState,
  PlayerQuality,
  makeEmptyStats,
} from '../PlayerControls/types';
import {
  formatHlsCodecs,
  formatViewportFrames,
  formatVolume,
  hlsConnectionSpeedKbps,
  hlsForwardBufferSeconds,
  hlsLiveLatencySeconds,
  hlsLiveMode,
  hlsMeasuredFps,
  hlsPlaylistFps,
  hlsPlaylistSegments,
  hlsResolution,
  hlsVideoBitrateKbps,
  pushSparkline,
  videoAspectRatio,
} from '../PlayerControls/stats';
import { LATENCY_COMPENSATION_ENABLED } from '../settings-menu';
import styles from './OwncastPlayer.module.scss';

const PLAYER_VOLUME = 'owncast_volume';

// The heartbeat reports the quality the player settled on and the decoded
// resolution alongside the viewer count; both are read from this holder so the
// module-level reporter always sees the latest values.
// VhsRepresentation is the subset of a VHS representation the quality menu needs.
type VhsRepresentation = {
  id?: string;
  enabled?: (value?: boolean) => boolean | void;
};

// VhsHandler is the subset of the video.js VHS tech wrapper used here. It is not
// an hls.js instance: it exposes representations() and playlistController_.
type VhsHandler = {
  representations?: () => VhsRepresentation[];
  playlists?: { media?: () => { uri?: string } | null };
  playlistController_?: { fastQualityChange_?: () => void };
};

// variantIndexFromRepresentation extracts the configured variant index from a
// representation id such as "0-0/stream.m3u8" or "1-1/stream.m3u8".
const variantIndexFromRepresentation = (representation: VhsRepresentation): number | null => {
  const id = representation?.id;
  if (!id) return null;

  const directory = id.split('/')[0];
  const index = Number(directory.split('-')[0]);

  return Number.isInteger(index) ? index : null;
};

// activeVariantIndex reports the variant VHS is actually playing, read from the
// media playlist currently in use, so labels describe playback rather than the
// menu selection.
const activeVariantIndex = (vhs: VhsHandler | undefined): number | null => {
  const uri = String(vhs?.playlists?.media?.()?.uri ?? '');
  const match = /(?:^|\/)(\d+)\/stream\.m3u8/.exec(uri);

  return match ? Number(match[1]) : null;
};

const pingTarget = {
  quality: 'auto',
  readQuality: null as (() => string) | null,
  video: null as HTMLVideoElement | null,
  measureLatency: null as (() => number | null) | null,
};
const ping = new ViewerReporter(() => ({
  protocol: 'hls' as const,
  quality: pingTarget.readQuality ? pingTarget.readQuality() : pingTarget.quality,
  // Measured per heartbeat: the playlist arrives after playback starts, so a
  // value captured once at 'playing' would stay null forever.
  latencyMs: pingTarget.measureLatency ? pingTarget.measureLatency() : null,
  resolution: videoResolution(pingTarget.video),
}));

// measureHlsLatencyMs mirrors the stats panel measurement: the playlist's
// program-date-time stamps give the real latency, the live tracker only gives the
// distance to the seekable edge. clockSkewMs aligns the local clock with server time.
const measureHlsLatencyMs = (player, clockSkewMs = 0): number | null => {
  if (!player) return null;

  try {
    const vhs = player.tech({ IWillNotUseThisInPlugins: true })?.vhs;
    const playhead = Number(player.currentTime()) || 0;
    let liveEdgeLatency: number | null = null;
    const liveCurrent = Number(player.liveTracker?.liveCurrentTime?.()) || 0;
    if (liveCurrent > 0) liveEdgeLatency = Math.max(0, liveCurrent - playhead);

    const latency = hlsLiveLatencySeconds({
      nowMs: Date.now() + clockSkewMs,
      currentTime: playhead,
      segments: hlsPlaylistSegments(vhs),
      liveEdgeLatencySeconds: liveEdgeLatency,
    });

    // A plausible live latency is seconds, not minutes: a larger value means the
    // anchor segment was stale (clock skew, a stale playlist) and would be noise
    // in the viewer table.
    const plausible = (seconds: number | null): number | null => {
      if (seconds === null || !Number.isFinite(seconds) || seconds < 0 || seconds > 120) {
        return null;
      }

      return seconds * 1000;
    };

    const measured = plausible(latency);
    if (measured !== null) {
      return measured;
    }

    // Without usable program-date-time stamps the distance to the live edge is the
    // only measurable value; report it rather than nothing.
    return plausible(liveEdgeLatency);
  } catch {
    return null;
  }
};

export type OwncastPlayerProps = {
  source: string;
  online: boolean;
  initiallyMuted?: boolean;
  autoplay?: AutoplaySetting;
  title: string;
  className?: string;
  // Overlay controls (ported from the provided binary).
  transport?: TransportPreference;
  webrtcAvailable?: boolean;
  onTransportChange?: (transport: TransportPreference) => void;
  // WHEP failure message shown briefly in the reference-style error banner.
  transportError?: string;
};

export const OwncastPlayer: FC<OwncastPlayerProps> = ({
  source,
  online,
  initiallyMuted = false,
  autoplay = AutoplaySetting.Off,
  title,
  className,
  transport = 'auto',
  webrtcAvailable = false,
  onTransportChange = () => {},
  transportError,
}) => {
  const VideoSettingsService = useContext(VideoSettingsServiceContext);
  const playerRef = React.useRef(null);
  const containerRef = React.useRef<HTMLDivElement | null>(null);
  const playbackMetricsRef = React.useRef<PlaybackMetrics | null>(null);
  const latencyCompensatorRef = React.useRef<LatencyCompensator | null>(null);
  const latencyCompensatorEnabledRef = React.useRef(false);
  const [videoPlaying, setVideoPlaying] = useAtom(isVideoPlayingAtom);
  const [isPlaying, setIsPlaying] = useState(false);
  const [muted, setMuted] = useState(initiallyMuted);
  const [volume, setVolume] = useState(1);
  const [liveEdge, setLiveEdge] = useState(true);
  const [qualities, setQualities] = useState<VideoQuality[]>([]);
  // handlePlayerReady is captured once (its effect depends on the source only), so
  // it would otherwise read the empty quality list from first render forever. The
  // ref carries the current list into that closure.
  const qualitiesRef = useRef<VideoQuality[]>([]);
  // HLS quality is intentionally NOT persisted (reference behavior).
  const [selectedQuality, setSelectedQuality] = useState('auto');
  const selectedQualityRef = useRef('auto');
  // The variant actually playing, so "Auto" can show which rendition the
  // player settled on.
  const [activeQualityName, setActiveQualityName] = useState('');
  // The stats builder runs in an effect created once per panel session, so it reads
  // this ref instead of the state and reports the rendition actually playing.
  const activeQualityNameRef = useRef('');

  useEffect(() => {
    selectedQualityRef.current = selectedQuality;
  }, [selectedQuality]);
  const [transportErrorVisible, setTransportErrorVisible] = useState(false);
  // Seed from storage so the menu shows the saved state on the first paint,
  // exactly like the WebRTC player; the player itself applies it when ready.
  const [latencyEnabled, setLatencyEnabled] = useState(
    () => getLocalStorage(LATENCY_COMPENSATION_ENABLED) === 'true',
  );
  // The player box follows the decoded picture so a fixed container height can
  // never letterbox the video (which showed as black bars above and below).
  const [aspectRatio, setAspectRatio] = useState('16 / 9');
  const [fullscreen, setFullscreen] = useState(false);
  const [statsOpen, setStatsOpen] = useState(false);
  const [controlsVisible, setControlsVisible] = useState(true);
  // video.js buffering state, surfaced through the custom overlay spinner.
  const [buffering, setBuffering] = useState(false);
  const [stats, setStats] = useState<StatsSnapshot>(() => makeEmptyStats(false));
  const [sparklines, setSparklines] = useState<SparklineState>({ video: [], audio: [] });
  // Rolling HLS metering state for the stats effect: decoded-frame deltas,
  // WebKit decoded-byte deltas, VHS segment-counter deltas and /api/status values.
  const hlsMeterRef = React.useRef<{
    frames: number | null;
    sampledAt: number;
    decodedBytes: number | null;
    decodedAt: number;
    prevMediaBytes: number | null;
    prevMediaSeconds: number | null;
    prevMediaTransferMs: number | null;
    windowBitrateBytes: number | null;
    windowBitrateSeconds: number | null;
    windowTransferBytes: number | null;
    windowTransferMs: number | null;
    smoothedConnectionSpeedKbps: number | null;
    audioBitrateKbps: number | null;
    videoPipeline: string | null;
  }>({
    frames: null,
    sampledAt: 0,
    decodedBytes: null,
    decodedAt: 0,
    prevMediaBytes: null,
    prevMediaSeconds: null,
    prevMediaTransferMs: null,
    windowBitrateBytes: null,
    windowBitrateSeconds: null,
    windowTransferBytes: null,
    windowTransferMs: null,
    smoothedConnectionSpeedKbps: null,
    audioBitrateKbps: null,
    videoPipeline: null,
  });
  const clockSkew = useAtomValue(clockSkewAtom);
  const clockSkewRef = React.useRef<number>(Number(clockSkew) || 0);

  // A persisted volume of 0 is a mute the viewer chose on a previous visit
  // (handleVolume stores muted as 0). Restoring it is a manual mute, not an
  // autoplay one, so the big unmute overlay stays away.
  const savedVolume = typeof window !== 'undefined' ? getLocalStorage(PLAYER_VOLUME) : null;
  const startedMutedByViewer = savedVolume !== null && Number(savedVolume) === 0;

  const setSavedVolume = () => {
    const player = playerRef.current;
    if (!player) return;
    try {
      player.volume(getLocalStorage(PLAYER_VOLUME) || 1);
    } catch (err) {
      console.warn(err);
    }
  };

  const syncVolumeState = () => {
    const player = playerRef.current;
    if (!player) return;
    setMuted(Boolean(player.muted()) || player.volume() === 0);
    setVolume(Number(player.volume()) || 0);
  };

  const handleVolume = () => {
    const player = playerRef.current;
    if (!player) return;
    setLocalStorage(PLAYER_VOLUME, player.muted() ? 0 : player.volume());
    syncVolumeState();
  };

  const togglePlayback = () => {
    const player = playerRef.current;
    if (!player) return;
    if (player.paused()) {
      player.play();
    } else {
      player.pause();
    }
  };

  const toggleMute = () => {
    const player = playerRef.current;
    if (!player) return;
    if (player.muted() || player.volume() === 0) {
      if (player.volume() === 0) {
        player.volume(1);
      }
      player.muted(false);
    } else {
      player.muted(true);
    }
    handleVolume();
  };

  const setPlayerVolume = (next: number) => {
    const player = playerRef.current;
    if (!player) return;
    player.muted(false);
    player.volume(Math.max(0, Math.min(1, next)));
    handleVolume();
  };

  const toggleFullScreen = () => {
    const doc = document as Document & {
      webkitFullscreenElement?: Element | null;
      webkitExitFullscreen?: () => Promise<void> | void;
    };
    if (doc.fullscreenElement || doc.webkitFullscreenElement) {
      if (doc.exitFullscreen) {
        doc.exitFullscreen().catch(() => {});
      } else if (doc.webkitExitFullscreen) {
        Promise.resolve(doc.webkitExitFullscreen()).catch(() => {});
      }
      return;
    }

    // Request fullscreen on the outer player container rather than video.js's
    // inner .video-js element so the overlay control bar and Stats for nerds
    // panel stay inside the fullscreen subtree.
    const container = containerRef.current as
      (HTMLDivElement & { webkitRequestFullscreen?: () => Promise<void> | void }) | null;
    if (container?.requestFullscreen) {
      container.requestFullscreen().catch(() => {});
      return;
    }
    if (container?.webkitRequestFullscreen) {
      Promise.resolve(container.webkitRequestFullscreen()).catch(() => {});
      return;
    }

    // iOS Safari does not support Element.requestFullscreen on containers;
    // fall back to native video fullscreen when exposed.
    const video = ((playerRef.current?.el?.() as HTMLElement | undefined)?.querySelector('video') ||
      null) as (HTMLVideoElement & { webkitEnterFullscreen?: () => void }) | null;
    if (video?.webkitEnterFullscreen) {
      video.webkitEnterFullscreen();
      return;
    }

    if (playerRef.current) {
      if (playerRef.current.isFullscreen()) {
        playerRef.current.exitFullscreen();
      } else {
        playerRef.current.requestFullscreen();
      }
    }
  };

  const togglePip = () => {
    const video = ((playerRef.current?.el?.() as HTMLElement | undefined)?.querySelector('video') ||
      null) as
      | (HTMLVideoElement & {
          webkitPresentationMode?: string;
          webkitSupportsPresentationMode?: (mode: string) => boolean;
          webkitSetPresentationMode?: (mode: string) => void;
        })
      | null;
    if (!video) return;
    if (video.webkitPresentationMode === 'picture-in-picture') {
      video.webkitSetPresentationMode?.('inline');
      return;
    }
    if (video.webkitSupportsPresentationMode?.('picture-in-picture')) {
      video.webkitSetPresentationMode?.('picture-in-picture');
      return;
    }
    if (!document.pictureInPictureEnabled) return;
    if (document.pictureInPictureElement) {
      document.exitPictureInPicture().catch(() => {});
    } else {
      video.requestPictureInPicture?.().catch(() => {});
    }
  };

  const goLive = () => {
    try {
      playerRef.current?.liveTracker?.seekToLiveEdge?.();
    } catch {
      // Live tracker is unavailable on non-live sources.
    }
  };

  // applyQuality drives the VHS tech wrapper. In this video.js build
  // player.tech().vhs is NOT an hls.js instance: it exposes representations(),
  // playlists and playlistController_.fastQualityChange_(), but no levels or
  // currentLevel. Selecting a rendition therefore means enabling only that
  // representation (VHS's ABR only considers enabled ones) and then asking the
  // controller to switch immediately instead of waiting for the next selection
  // round, which is what made a single click appear to do nothing.
  const applyQuality = (qualityId: string) => {
    try {
      const vhs = playerRef.current?.tech?.({ IWillNotUseThisInPlugins: true })?.vhs as
        VhsHandler | undefined;
      const representations = vhs?.representations?.() ?? [];
      if (representations.length === 0) return false;

      const wanted = qualityId === 'auto' ? null : Number(qualityId);
      if (wanted !== null && !Number.isInteger(wanted)) return false;

      // Remember the previous flags: narrowing them without a successful switch would
      // leave ABR restricted to one rendition while playback never moved, which is what
      // made an early click look ignored.
      const previous = representations.map(representation => representation.enabled?.() !== false);

      representations.forEach((representation, index) => {
        const shouldEnable =
          wanted === null || variantIndexFromRepresentation(representation) === wanted;
        // enabled() without an argument is a getter; only write when it changes,
        // because VHS re-runs selection on every write.
        if (previous[index] === shouldEnable) return;
        representation.enabled?.(shouldEnable);
      });

      // Switch now rather than after the next segment boundary.
      try {
        vhs?.playlistController_?.fastQualityChange_?.();
      } catch {
        representations.forEach((representation, index) => {
          if (representation.enabled?.() !== previous[index]) {
            representation.enabled?.(previous[index]);
          }
        });

        return false;
      }

      return true;
    } catch {
      return false;
    }
  };

  const selectQuality = (qualityId: string) => {
    latencyCompensatorRef.current?.clearPinnedQualitySnapshot?.();
    setSelectedQuality(qualityId);
    applyQuality(qualityId);
  };

  const startLatencyCompensator = () => {
    if (!playerRef.current) return;
    if (!latencyCompensatorRef.current) {
      // Pin to the current rendition (blocking upswitches only) rather than
      // forcing the lowest tier, keeping high-quality-first Auto selection intact.
      latencyCompensatorRef.current = new LatencyCompensator(playerRef.current, {
        qualityPinMode: 'current',
      });
    }
    latencyCompensatorEnabledRef.current = true;
    latencyCompensatorRef.current.setClockSkew(clockSkewRef.current);
    latencyCompensatorRef.current.enable();
    setLocalStorage(LATENCY_COMPENSATION_ENABLED, true);
  };

  // Teardown only: releasing the compensator must not rewrite the stored
  // preference. The player unmounts when the viewer switches to WebRTC, and that
  // used to save "false", so the toggle the UI calls persisted came back off.
  const releaseLatencyCompensator = () => {
    if (latencyCompensatorRef.current) {
      latencyCompensatorRef.current.disable();
    }
    latencyCompensatorRef.current = null;
    latencyCompensatorEnabledRef.current = false;
  };

  const stopLatencyCompensator = () => {
    releaseLatencyCompensator();
    setLocalStorage(LATENCY_COMPENSATION_ENABLED, false);
  };

  const toggleLatency = () => {
    if (latencyCompensatorEnabledRef.current) {
      stopLatencyCompensator();
    } else {
      startLatencyCompensator();
    }
    setLatencyEnabled(latencyCompensatorEnabledRef.current);
    return latencyCompensatorEnabledRef.current;
  };

  const setupLatencyCompensator = player => {
    const tech = player.tech({ IWillNotUseThisInPlugins: true });
    if (!tech || !tech.vhs) {
      return;
    }
    const savedEnabled = getLocalStorage(LATENCY_COMPENSATION_ENABLED) === 'true';
    if (savedEnabled) {
      startLatencyCompensator();
      setLatencyEnabled(true);
    } else {
      stopLatencyCompensator();
      setLatencyEnabled(false);
    }
  };

  const setupUnmuteButton = (player, videojs) => {
    const VJSButtonClass = videojs.getComponent('Button');

    class UnmuteButton extends VJSButtonClass {
      constructor() {
        super(player);
      }

      // eslint-disable-next-line class-methods-use-this
      handleClick() {
        player.muted(false);
        if (player.volume() === 0) {
          // Unmuting restores full volume: mobile hides the volume slider, so this
          // notice is the only way to get sound back there, and a persisted 0.7
          // would leave it quiet.
          player.volume(1);
        }
        handleVolume();
      }
    }

    const unmuteButton = new UnmuteButton();
    unmuteButton.addClass('vjs-big-unmute-button');
    // Kept in English on purpose: this is an action hint, not a translated label.
    const unmuteLabel = 'Unmute';
    unmuteButton.controlText(unmuteLabel);
    const iconPlaceholder = unmuteButton.el().querySelector('.vjs-icon-placeholder');
    if (iconPlaceholder) {
      iconPlaceholder.innerHTML =
        '<svg viewBox="64 64 896 896" fill="currentColor" fill-rule="evenodd" aria-hidden="true" focusable="false"><path d="M771.91 115a31.65 31.65 0 00-17.42 5.27L400 351.97H236a16 16 0 00-16 16v288.06a16 16 0 0016 16h164l354.5 231.7a31.66 31.66 0 0017.42 5.27c16.65 0 32.08-13.25 32.08-32.06V147.06c0-18.8-15.44-32.06-32.09-32.06"></path></svg>';
    }
    // A static label next to the icon; video.js only offers a visually hidden
    // control text, which is revealed on hover and shifts the pill.
    const unmuteLabelSpan = document.createElement('span');
    unmuteLabelSpan.textContent = unmuteLabel;
    unmuteButton.el().appendChild(unmuteLabelSpan);
    player.addChild(unmuteButton);

    const inaudible = () => player.muted() || player.volume() === 0;
    // Kept for the autoplay-success handler below; the notice itself is driven by
    // the audible state now.
    let mutedByAutoplay = !startedMutedByViewer && !player.paused() && inaudible();

    const updateUnmuteButton = () => {
      if (!inaudible()) {
        mutedByAutoplay = false;
      }
      // Show the notice whenever the player is audible-off and playing, not only
      // for the first autoplay-muted case: muting again later must show it too.
      if (!player.paused() && inaudible()) {
        unmuteButton.show();
      } else {
        unmuteButton.hide();
      }
    };

    player.on('autoplay-success', () => {
      mutedByAutoplay = !startedMutedByViewer && inaudible();
      void mutedByAutoplay;
      updateUnmuteButton();
    });

    player.on(['playing', 'pause', 'ended', 'volumechange'], updateUnmuteButton);
    updateUnmuteButton();
  };

  // Sync fullscreen button state with the document fullscreen element so
  // container-level fullscreen (wrapping PlayerControls + StatsPanel) updates
  // accurately across standard and WebKit browsers.
  useEffect(() => {
    const onFullscreenChange = () => {
      const doc = document as Document & { webkitFullscreenElement?: Element | null };
      setFullscreen(Boolean(doc.fullscreenElement || doc.webkitFullscreenElement));
    };
    document.addEventListener('fullscreenchange', onFullscreenChange);
    document.addEventListener('webkitfullscreenchange', onFullscreenChange);
    return () => {
      document.removeEventListener('fullscreenchange', onFullscreenChange);
      document.removeEventListener('webkitfullscreenchange', onFullscreenChange);
    };
  }, []);

  // Live edge / behind-live tracking (HLS only; WebRTC is always live).
  useEffect(() => {
    const timer = setInterval(() => {
      const player = playerRef.current;
      if (!player?.liveTracker) return;
      try {
        const current = Number(player.currentTime()) || 0;
        const liveCurrent = Number(player.liveTracker.liveCurrentTime?.()) || 0;
        const behind = Math.max(0, liveCurrent - current);
        const atEdge = behind < 8;
        setLiveEdge(atEdge);
      } catch {
        // Live tracker may not be ready.
      }
    }, 1000);
    return () => clearInterval(timer);
  }, []);

  // Keep the player box in sync with the decoded picture.
  useEffect(() => {
    const sync = () => {
      const video =
        (playerRef.current?.el?.() as HTMLElement | undefined)?.querySelector('video') || null;
      if (!video) return;
      setAspectRatio(videoAspectRatio(video.videoWidth, video.videoHeight));
    };
    sync();
    const timer = setInterval(sync, 1000);

    return () => clearInterval(timer);
  }, []);

  // Sample HLS playback stats at 1 Hz while the Stats for nerds panel is open.
  // Measured the same way as the provided player: VHS segment bytes / loaded
  // seconds for the video bitrate, bytes / transfer duration for the
  // connection speed, decoded frame deltas (+ playlist FRAME-RATE fallback)
  // for fps, and the public /api/status ingest audio bitrate (polled while the
  // panel is open). HLS never reports RTT/loss from navigator.connection.
  useEffect(() => {
    if (!statsOpen) return undefined;
    const meter = hlsMeterRef.current;
    meter.frames = null;
    meter.sampledAt = 0;
    meter.decodedBytes = null;
    meter.decodedAt = 0;
    meter.prevMediaBytes = null;
    meter.prevMediaSeconds = null;
    meter.prevMediaTransferMs = null;
    meter.windowBitrateBytes = null;
    meter.windowBitrateSeconds = null;
    meter.windowTransferBytes = null;
    meter.windowTransferMs = null;
    meter.smoothedConnectionSpeedKbps = null;
    setSparklines({ video: [], audio: [] });
    let disposed = false;
    let statusAbort: AbortController | null = null;

    const readStatus = () => {
      statusAbort?.abort();
      statusAbort = new AbortController();
      fetch('/api/status', { cache: 'no-store', signal: statusAbort.signal })
        .then(response => (response.ok ? response.json() : null))
        .then(data => {
          if (disposed || !data) return;
          const audio = Number(data.audioBitrate);
          meter.audioBitrateKbps = Number.isFinite(audio) && audio > 0 ? audio : null;
          meter.videoPipeline = typeof data.videoPipeline === 'string' ? data.videoPipeline : null;
        })
        .catch(() => {});
    };
    readStatus();
    const statusTimer = setInterval(readStatus, 2000);

    const build = () => {
      const player = playerRef.current;
      if (!player || disposed) return;
      const el = player.el?.() as HTMLElement | undefined;
      const video = el?.querySelector('video') as HTMLVideoElement | null;
      const tech = player.tech?.({ IWillNotUseThisInPlugins: true });
      const vhs = tech?.vhs;
      const quality = video?.getVideoPlaybackQuality?.();
      const now = typeof performance !== 'undefined' ? performance.now() : Date.now();

      const totalFrames =
        typeof quality?.totalVideoFrames === 'number' ? quality.totalVideoFrames : null;
      let measuredFps: number | null = null;
      if (totalFrames !== null && meter.frames !== null && meter.sampledAt > 0) {
        measuredFps = hlsMeasuredFps(totalFrames - meter.frames, (now - meter.sampledAt) / 1000);
      }
      if (totalFrames !== null) {
        meter.frames = totalFrames;
        meter.sampledAt = now;
      }

      // WebKit exposes a decoded-byte counter, the most direct bitrate source.
      const decodedVideo = video as
        (HTMLVideoElement & { webkitVideoDecodedByteCount?: number }) | null;
      const decodedBytes = Number(decodedVideo?.webkitVideoDecodedByteCount);
      let decodedBitsPerSecond: number | null = null;
      if (
        Number.isFinite(decodedBytes) &&
        decodedBytes > 0 &&
        meter.decodedBytes !== null &&
        meter.decodedAt > 0 &&
        now > meter.decodedAt
      ) {
        decodedBitsPerSecond =
          ((decodedBytes - meter.decodedBytes) * 8) / ((now - meter.decodedAt) / 1000);
      }
      meter.decodedBytes = Number.isFinite(decodedBytes) ? decodedBytes : null;
      meter.decodedAt = now;

      // Resolve the representation VHS is actually playing (not simply the first
      // enabled rendition, which is always index 0 in Auto mode).
      const mediaPlaylist = vhs?.playlists?.media?.() ?? null;
      const playingIndex = activeVariantIndex(vhs);
      const representations =
        typeof vhs?.representations === 'function' ? vhs.representations() : [];
      const activeRepresentation = Array.isArray(representations)
        ? ((playingIndex !== null
            ? representations.find(
                representation => variantIndexFromRepresentation(representation) === playingIndex,
              )
            : null) ??
          (mediaPlaylist?.id
            ? representations.find(representation => representation?.id === mediaPlaylist.id)
            : null) ??
          representations.find(representation => representation?.enabled?.()))
        : null;
      const playlistAttributes =
        mediaPlaylist?.attributes ?? activeRepresentation?.attributes ?? null;
      const playlistFps = hlsPlaylistFps(
        playlistAttributes,
        activeRepresentation?.name ??
          (playingIndex !== null
            ? qualitiesRef.current.find(item => item.index === playingIndex)?.name
            : null) ??
          qualitiesRef.current.find(item => String(item.index) === selectedQualityRef.current)
            ?.name ??
          null,
      );
      const fps = measuredFps ?? playlistFps;

      // Video.js VHS exposes cumulative transfer counters under vhs.stats.*
      // (fall back to top-level vhs.* if a mock/version puts them there). Use
      // atomic segment-completion delta pairs so the chart tracks recent bitrate
      // and download speed without ever mixing delta numerators with cumulative
      // denominators.
      const parseOptionalFinite = (value: unknown): number | null => {
        if (value === null || value === undefined || value === '') return null;
        const parsed = Number(value);
        return Number.isFinite(parsed) ? parsed : null;
      };
      const vhsStats = vhs?.stats ?? vhs;
      const cumBytes = parseOptionalFinite(vhsStats?.mediaBytesTransferred);
      const cumSeconds = parseOptionalFinite(vhsStats?.mediaSecondsLoaded);
      const cumTransferMs = parseOptionalFinite(vhsStats?.mediaTransferDuration);

      if (cumBytes !== null) {
        if (meter.prevMediaBytes === null || cumBytes < meter.prevMediaBytes) {
          meter.windowBitrateBytes = cumBytes;
          meter.windowBitrateSeconds = cumSeconds;
          meter.windowTransferBytes = cumBytes;
          meter.windowTransferMs = cumTransferMs;
        } else if (cumBytes > meter.prevMediaBytes) {
          const deltaBytes = cumBytes - meter.prevMediaBytes;
          const deltaSeconds =
            cumSeconds !== null && meter.prevMediaSeconds !== null
              ? cumSeconds - meter.prevMediaSeconds
              : null;
          const deltaTransferMs =
            cumTransferMs !== null && meter.prevMediaTransferMs !== null
              ? cumTransferMs - meter.prevMediaTransferMs
              : null;
          if (deltaSeconds !== null && deltaSeconds > 0) {
            meter.windowBitrateBytes = deltaBytes;
            meter.windowBitrateSeconds = deltaSeconds;
          }
          if (deltaTransferMs !== null && deltaTransferMs >= 5) {
            meter.windowTransferBytes = deltaBytes;
            meter.windowTransferMs = deltaTransferMs;
          }
        }
        meter.prevMediaBytes = cumBytes;
        meter.prevMediaSeconds = cumSeconds;
        meter.prevMediaTransferMs = cumTransferMs;
      }

      const rawBandwidth =
        mediaPlaylist?.attributes?.BANDWIDTH ?? activeRepresentation?.bandwidth ?? null;
      const commonMeterInput = {
        systemBandwidthBps: parseOptionalFinite(vhs?.systemBandwidth),
        representationBandwidthBps: parseOptionalFinite(rawBandwidth),
        decodedBitsPerSecond,
        audioBitrateKbps: meter.audioBitrateKbps,
      };
      const hasWindowBitrate =
        meter.windowBitrateBytes !== null && meter.windowBitrateSeconds !== null;
      const hasWindowTransfer =
        meter.windowTransferBytes !== null && meter.windowTransferMs !== null;
      const videoBitrateKbps = hlsVideoBitrateKbps({
        ...commonMeterInput,
        mediaBytesTransferred: hasWindowBitrate ? meter.windowBitrateBytes : cumBytes,
        mediaSecondsLoaded: hasWindowBitrate ? meter.windowBitrateSeconds : cumSeconds,
        mediaTransferDurationMs: null,
      });
      const rawConnectionSpeedKbps = hlsConnectionSpeedKbps(
        {
          ...commonMeterInput,
          mediaBytesTransferred: hasWindowTransfer ? meter.windowTransferBytes : cumBytes,
          mediaSecondsLoaded: null,
          mediaTransferDurationMs: hasWindowTransfer ? meter.windowTransferMs : cumTransferMs,
        },
        videoBitrateKbps,
      );
      if (rawConnectionSpeedKbps !== null) {
        meter.smoothedConnectionSpeedKbps =
          meter.smoothedConnectionSpeedKbps === null
            ? rawConnectionSpeedKbps
            : meter.smoothedConnectionSpeedKbps * 0.65 + rawConnectionSpeedKbps * 0.35;
      }
      const connectionSpeedKbps = meter.smoothedConnectionSpeedKbps;
      const resolution = hlsResolution(video?.videoWidth, video?.videoHeight, fps);
      const dpr =
        typeof window !== 'undefined' &&
        Number.isFinite(window.devicePixelRatio) &&
        window.devicePixelRatio > 0
          ? window.devicePixelRatio
          : 1;
      const hasVideoBox = Boolean(video && video.clientWidth > 0 && video.clientHeight > 0);
      const viewportWidth = hasVideoBox
        ? video.clientWidth
        : typeof window === 'undefined'
          ? 0
          : window.innerWidth;
      const viewportHeight = hasVideoBox
        ? video.clientHeight
        : typeof window === 'undefined'
          ? 0
          : window.innerHeight;
      const optimalResolution = hasVideoBox
        ? hlsResolution(
            Math.round(video.clientWidth * dpr),
            Math.round(video.clientHeight * dpr),
            null,
          )
        : resolution;
      const audioBitrateKbps = meter.audioBitrateKbps;
      const volumeInfo = formatVolume(video?.volume ?? 1, Boolean(video?.muted));
      const bufferedRanges: { start: number; end: number }[] = [];
      if (video?.buffered) {
        for (let index = 0; index < video.buffered.length; index += 1) {
          bufferedRanges.push({
            start: video.buffered.start(index),
            end: video.buffered.end(index),
          });
        }
      }
      const currentPlayhead = Number(video?.currentTime ?? player.currentTime?.()) || 0;
      const bufferHealth = hlsForwardBufferSeconds(bufferedRanges, currentPlayhead);
      let liveEdgeLatency: number | null = null;
      try {
        const liveCurrent = Number(player.liveTracker?.liveCurrentTime?.()) || 0;
        if (liveCurrent > 0) liveEdgeLatency = Math.max(0, liveCurrent - currentPlayhead);
      } catch {
        liveEdgeLatency = null;
      }
      // Real latency comes from the playlist's program-date-time stamps adjusted
      // by clockSkew; the live tracker only measures the distance to the seekable edge.
      const latency = hlsLiveLatencySeconds({
        nowMs: Date.now() + clockSkewRef.current,
        currentTime: currentPlayhead,
        segments: hlsPlaylistSegments(vhs),
        liveEdgeLatencySeconds: liveEdgeLatency,
      });

      const viewportFrames = formatViewportFrames(
        viewportWidth,
        viewportHeight,
        quality ? quality.droppedVideoFrames : null,
        quality ? quality.totalVideoFrames : null,
      );
      setStats({
        collecting: false,
        isWebRTC: false,
        streamId: source ? source.split('/').filter(Boolean).slice(-2).join('/') : 'HLS',
        viewport: viewportFrames,
        frames: viewportFrames,
        resolution,
        optimalResolution,
        volume: volumeInfo.volume,
        normalizedVolume: volumeInfo.normalizedVolume,
        codecs: formatHlsCodecs(playlistAttributes?.CODECS ?? null),
        sdp: '—',
        // The rendition name only: the operator asked for the real quality, not a
        // wrapper around the word auto.
        qualityName:
          selectedQualityRef.current === 'auto'
            ? activeQualityNameRef.current
              ? 'Auto (' + activeQualityNameRef.current + ')'
              : 'Auto'
            : qualitiesRef.current.find(item => String(item.index) === selectedQualityRef.current)
                ?.name || selectedQualityRef.current,
        videoBitrateKbps,
        audioBitrateKbps,
        connectionSpeedKbps,
        rttMs: null,
        jitterMs: null,
        packetsLost: null,
        packetsReceived: null,
        bufferSeconds: bufferHealth,
        liveLatencySeconds: latency,
        liveMode: hlsLiveMode(meter.videoPipeline),
        date: new Date().toLocaleString(),
      });
      setSparklines(current => ({
        video:
          videoBitrateKbps !== null
            ? pushSparkline(current.video, videoBitrateKbps)
            : current.video,
        audio:
          audioBitrateKbps !== null
            ? pushSparkline(current.audio, audioBitrateKbps)
            : current.audio,
      }));
    };

    build();
    const timer = setInterval(build, 1000);
    return () => {
      disposed = true;
      clearInterval(timer);
      clearInterval(statusTimer);
      statusAbort?.abort();
    };
  }, [statsOpen, source]);

  // Register keyboard shortcut for the space bar to toggle playback
  useHotkeys(
    'space',
    e => {
      const target = e.target as HTMLElement | null;
      if (
        target?.closest?.('button, a, input, select, textarea, [role="button"], [role="slider"]')
      ) {
        return;
      }
      e.preventDefault();
      togglePlayback();
    },
    { enableOnContentEditable: false },
  );

  useHotkeys('f', toggleFullScreen, { enableOnContentEditable: false });
  useHotkeys('m', toggleMute, { enableOnContentEditable: false });
  useHotkeys(
    'i',
    () => {
      togglePip();
    },
    { enableOnContentEditable: false },
  );
  useHotkeys(
    '0',
    () => {
      const player = playerRef.current;
      if (player) setPlayerVolume((Number(player.volume()) || 0) + 0.1);
    },
    {
      enableOnContentEditable: false,
    },
  );
  useHotkeys(
    '9',
    () => {
      const player = playerRef.current;
      if (!player || player.muted()) return;
      setPlayerVolume((Number(player.volume()) || 0) - 0.1);
    },
    {
      enableOnContentEditable: false,
    },
  );

  const navConnection =
    typeof navigator !== 'undefined'
      ? (
          navigator as Navigator & {
            connection?: { saveData?: boolean; effectiveType?: string };
          }
        ).connection
      : undefined;
  const preferLowInitial =
    navConnection?.saveData === true ||
    navConnection?.effectiveType === 'slow-2g' ||
    navConnection?.effectiveType === '2g' ||
    navConnection?.effectiveType === '3g';
  const startsInaudible = initiallyMuted || startedMutedByViewer;
  const autoplayMode = autoplayModeForSetting(
    autoplay,
    readAutoplayPreferences({ startsInaudible }),
  );

  const videoJsOptions = {
    autoplay: autoplayMode,
    controls: false,
    bigPlayButton: false,
    responsive: true,
    fluid: false,
    fill: true,
    playsinline: true,
    liveui: false,
    preload: 'auto',
    muted: initiallyMuted,
    html5: {
      vhs: {
        // High-quality-first Auto: start on the highest available rendition
        // unless save-data or slow cellular is signaled, then let VHS ABR
        // downgrade smoothly if real segment throughput cannot sustain it.
        enableLowInitialPlaylist: preferLowInitial,
        limitRenditionByPlayerDimensions: false,
        experimentalBufferBasedABR: true,
        // Chromium caps navigator.connection.downlink at 10 Mbps, which would
        // falsely exclude 12+ Mbps passthrough tiers on high-speed links.
        useNetworkInformationApi: false,
        ...(preferLowInitial ? {} : { bandwidth: 100_000_000 }),
        maxPlaylistRetries: 30,
      },
    },
    liveTracker: {
      trackingThreshold: 0,
      liveTolerance: 15,
    },
    sources: [
      {
        src: source,
        type: 'application/x-mpegURL',
      },
    ],
  };

  const handlePlayerReady = async (player, videojs) => {
    let disposed = false;
    playerRef.current = player;
    setSavedVolume();
    setupUnmuteButton(player, videojs);

    pingTarget.video = (player.el()?.querySelector('video') as HTMLVideoElement | null) ?? null;

    player.on('dispose', () => {
      disposed = true;
      releaseLatencyCompensator();
      playbackMetricsRef.current?.stop();
      playbackMetricsRef.current = null;
      ping.stop();
      if (playerRef.current === player) {
        playerRef.current = null;
      }
    });

    player.on('waiting', () => setBuffering(true));
    player.on('canplay', () => setBuffering(false));
    player.on('seeked', () => setBuffering(false));
    pingTarget.measureLatency = () => measureHlsLatencyMs(player, clockSkewRef.current);

    // renditionName resolves the configured variant name for an HLS variant index.
    // /api/video/variants is sorted by passthrough/bitrate descending, so match
    // by quality.index rather than array position.
    const renditionName = (variantIndex: number | null): string => {
      if (variantIndex === null) return '';

      return qualitiesRef.current.find(quality => quality.index === variantIndex)?.name || '';
    };

    // activeRenditionName reads the playlist VHS is actually playing, so the menu,
    // the stats panel and the heartbeat describe playback rather than the selection.
    const activeRenditionName = (): string => {
      try {
        const vhs = player.tech({ IWillNotUseThisInPlugins: true })?.vhs as VhsHandler | undefined;

        return renditionName(activeVariantIndex(vhs));
      } catch {
        return '';
      }
    };

    const updateActiveQuality = () => {
      const name = activeRenditionName();
      activeQualityNameRef.current = name;
      setActiveQualityName(name);
      pingTarget.quality = name || 'auto';
    };

    // The heartbeat reports the active rendition per sample, not the last selection.
    pingTarget.readQuality = activeRenditionName;

    // ABR can switch renditions while playing, so keep the label in step.
    const activeQualityTimer = setInterval(() => {
      if (player.paused()) return;
      updateActiveQuality();
    }, 5000);

    player.on('dispose', () => clearInterval(activeQualityTimer));

    player.on('playing', () => {
      updateActiveQuality();
      ping.start();
      setVideoPlaying(true);
      setIsPlaying(true);
      setStats(prev => ({ ...prev, collecting: true }));
    });

    player.on('pause', () => {
      ping.stop();
      setVideoPlaying(false);
      setIsPlaying(false);
    });

    player.on('ended', () => {
      ping.stop();
      setVideoPlaying(false);
      setIsPlaying(false);
    });

    // Sync UI state on volumechange without persisting programmatic autoplay
    // mute fallbacks to localStorage; user actions persist via handleVolume().
    player.on('volumechange', syncVolumeState);
    player.on('fullscreenchange', () => setFullscreen(Boolean(player.isFullscreen())));
    const innerVideo = (player.el()?.querySelector('video') as HTMLVideoElement | null) ?? null;
    const onWebkitBeginFullscreen = () => setFullscreen(true);
    const onWebkitEndFullscreen = () => setFullscreen(false);
    innerVideo?.addEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
    innerVideo?.addEventListener('webkitendfullscreen', onWebkitEndFullscreen);
    player.on('dispose', () => {
      innerVideo?.removeEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
      innerVideo?.removeEventListener('webkitendfullscreen', onWebkitEndFullscreen);
    });
    syncVolumeState();

    playbackMetricsRef.current?.stop();
    playbackMetricsRef.current = new PlaybackMetrics(player, videojs);
    playbackMetricsRef.current.setClockSkew(clockSkewRef.current);

    try {
      const fetchedQualities = await VideoSettingsService.getVideoQualities();
      if (disposed || player.isDisposed?.() || playerRef.current !== player) {
        return;
      }
      qualitiesRef.current = fetchedQualities;
      setQualities(fetchedQualities);
    } catch (err) {
      console.warn('Unable to load HLS qualities', err);
    }

    if (disposed || player.isDisposed?.() || playerRef.current !== player) {
      return;
    }

    setupLatencyCompensator(player);
  };

  // Reference-style transport error banner: shown for 5s after a WHEP failure
  // while the player has fallen back to HLS.
  useEffect(() => {
    if (!transportError) {
      setTransportErrorVisible(false);
      return undefined;
    }
    setTransportErrorVisible(true);
    const timer = setTimeout(() => setTransportErrorVisible(false), 5000);
    return () => clearTimeout(timer);
  }, [transportError]);

  useEffect(() => {
    const numericSkew = Number(clockSkew) || 0;
    clockSkewRef.current = numericSkew;
    if (playbackMetricsRef.current) {
      playbackMetricsRef.current.setClockSkew(numericSkew);
    }
    if (latencyCompensatorRef.current) {
      latencyCompensatorRef.current.setClockSkew(numericSkew);
    }
  }, [clockSkew]);

  useEffect(
    () => () => {
      releaseLatencyCompensator();
      playbackMetricsRef.current?.stop();
      playbackMetricsRef.current = null;
      ping.stop();
      // The heartbeat target is module-level; drop the references to the
      // disposed player so its video element and closures can be collected
      // and a heartbeat cannot sample it before the next player is ready.
      pingTarget.video = null;
      pingTarget.measureLatency = null;
      pingTarget.readQuality = null;
      pingTarget.quality = 'auto';
      setVideoPlaying(false);
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [],
  );

  const qualityOptions: PlayerQuality[] = qualities.map(quality => ({
    id: String(quality.index),
    name: quality.name,
  }));

  return (
    <ErrorBoundary
      // eslint-disable-next-line react/no-unstable-nested-components
      fallbackRender={({ error, resetErrorBoundary }) => (
        <ComponentError
          componentName="OwncastPlayer"
          message={getErrorMessage(error)}
          retryFunction={resetErrorBoundary}
        />
      )}
    >
      <div
        ref={containerRef}
        className={classNames(styles.container, className)}
        id="player"
        data-protocol="hls"
        style={{ '--video-aspect-ratio': aspectRatio } as CSSProperties}
      >
        {online && (
          <div className={styles.player} data-controls-visible={controlsVisible ? 'true' : 'false'}>
            <VideoJS options={videoJsOptions} onReady={handlePlayerReady} aria-label={title} />
            {transportErrorVisible && (
              <div className={styles.transportError} data-testid="transport-error">
                <Translation
                  translationKey={Localization.Frontend.Player.webrtcUnavailableNotice}
                  defaultText="WebRTC is unavailable; using HLS."
                />
              </div>
            )}
            <PlayerControls
              playing={isPlaying && videoPlaying}
              muted={muted}
              volume={volume}
              transport={transport}
              activeTransport="hls"
              webrtcAvailable={webrtcAvailable}
              qualities={qualityOptions}
              selectedQuality={selectedQuality}
              activeQualityName={activeQualityName}
              latencyEnabled={latencyEnabled}
              liveEdge={liveEdge}
              stats={stats}
              sparklines={sparklines}
              loading={buffering}
              statsOpen={statsOpen}
              fullscreen={fullscreen}
              onControlsVisibilityChange={setControlsVisible}
              callbacks={{
                onTogglePlay: togglePlayback,
                onToggleMute: toggleMute,
                onVolumeChange: setPlayerVolume,
                onGoLive: goLive,
                onTransportChange,
                onQualityChange: selectQuality,
                onToggleLatency: toggleLatency,
                onToggleStats: () => {
                  setStatsOpen(open => {
                    if (!open) setStats(prev => ({ ...prev, collecting: true }));
                    return !open;
                  });
                },
                onTogglePip: togglePip,
                onToggleFullscreen: toggleFullScreen,
              }}
            />
          </div>
        )}
        <div className={styles.poster}>
          {!videoPlaying && (
            <VideoPoster online={online} initialSrc="/thumbnail.jpg" src="/thumbnail.jpg" />
          )}
        </div>
      </div>
    </ErrorBoundary>
  );
};

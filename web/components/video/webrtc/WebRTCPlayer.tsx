import { CSSProperties, FC, useCallback, useContext, useEffect, useRef, useState } from 'react';
import { useAtomValue } from 'jotai';
import classNames from 'classnames';
import { useHotkeys } from 'react-hotkeys-hook';
import { useTranslation } from 'next-export-i18n';
import MutedFilled from '@ant-design/icons/MutedFilled';

import { clockSkewAtom } from '../../stores/ClientConfigStore';
import { autoplayModeForSetting } from '../../../utils/autoplay';
import { getLocalStorage, setLocalStorage } from '../../../utils/localStorage';
import { Localization } from '../../../types/localization';
import { Translation } from '../../ui/Translation/Translation';
import { VideoPoster } from '../VideoPoster/VideoPoster';
import { WHEPIceServer } from '../../../interfaces/whep.model';
import { WebRTCVariantInfo } from '../../../interfaces/client-config.model';
import { WHEPError } from '../../../services/whep-client';
import { ConnectWHEPRequest, WHEPSessionHandle, connectWHEP } from '../../../services/whep-client';
import { ClientConfigServiceContext } from '../../../services/client-config-service';
import { freshIceServers, hasIceCredentials } from './ice-refresh';
import {
  startWebRTCStatsBeacon,
  WebRTCStatsBeacon,
  collectWebRTCStatsPanel,
  collectVideoInboundTotals,
  chooseEncodedWebRTCVariant,
  chooseNextLowerWebRTCVariant,
  packetLossPctFor,
  VideoInboundTotals,
  AUTO_QUALITY_SWITCH_LOSS_PCT,
  AUTO_QUALITY_SWITCH_SAMPLES,
  AUTO_QUALITY_SAMPLE_INTERVAL_MS,
  formatWebRTCResolution,
  plausibleFrameRate,
  summarizeSDP,
  webRTCLiveMode,
} from './webrtc-stats';
import { PlayerControls } from '../PlayerControls/PlayerControls';
import {
  TransportPreference,
  StatsSnapshot,
  SparklineState,
  makeEmptyStats,
} from '../PlayerControls/types';
import {
  formatViewportFrames,
  formatVolume,
  pushSparkline,
  videoAspectRatio,
} from '../PlayerControls/stats';
import { LATENCY_STORAGE_KEY } from '../PlayerControls/preferences';
import {
  ViewerReporter,
  videoResolution,
  webrtcLatencyMs,
  currentAccessToken,
} from '../../../utils/viewer-report';
import styles from './WebRTCPlayer.module.scss';

const PLAYER_VOLUME = 'owncast_volume';
// Unmuting restores full volume: mobile has no slider, and the persisted volume
// may be zero, which would leave the viewer silent after unmuting.
const AUTOPLAY_FALLBACK_VOLUME = 1;
// Brief grace period for transient ICE "disconnected" hiccups (e.g. Wi-Fi roam)
// before tearing down the session and attempting recovery.
const ICE_DISCONNECT_GRACE_MS = 5000;
// Attempt one automatic WHEP reconnect on mid-stream transport failure before
// surfacing an error / triggering HLS fallback.
const MAX_RUNTIME_RECONNECTS = 1;
// Loss-free time Auto waits before returning from a lower rendition to the top
// one; doubled after every attempt up to the maximum.
const AUTO_QUALITY_RECOVERY_INITIAL_MS = 2 * 60 * 1000;
const AUTO_QUALITY_RECOVERY_MAX_MS = 30 * 60 * 1000;
// Browsers ignore HTMLMediaElement.playbackRate for live WebRTC MediaStreams,
// and jitterBufferTarget=0 only removes the artificial floor rather than
// capping adaptive buffer growth during upstream packet-loss bursts. When the
// browser's own receiver jitter buffer stays bloated beyond this threshold for
// several consecutive samples, reconnecting the WHEP session cleanly flushes
// the receiver buffer back to the live edge.
const WEBRTC_CATCHUP_BUFFER_THRESHOLD_S = 2.0;
const WEBRTC_CATCHUP_BUFFER_RESET_S = 1.5;
const WEBRTC_CATCHUP_SUSTAINED_SAMPLES = 4;
const WEBRTC_CATCHUP_COOLDOWN_MS = 30_000;

export type WebRTCPlayerProps = {
  whepUrl: string;
  variants?: WebRTCVariantInfo[];
  online: boolean;
  autoplay?: string;
  initiallyMuted?: boolean;
  title: string;
  className?: string;
  iceServers?: WHEPIceServer[];
  onFallback?: (error: WHEPError) => void;
  onReady?: (session: WHEPSessionHandle) => void;
  // Injectable for tests and Storybook; defaults to the real WHEP client.
  sessionFactory?: (request: ConnectWHEPRequest) => Promise<WHEPSessionHandle>;
  statsEndpoint?: string;
  statsIntervalMs?: number;
  enableStats?: boolean;
  // Overlay player controls (ported from the provided binary).
  transport?: TransportPreference;
  webrtcAvailable?: boolean;
  onTransportChange?: (transport: TransportPreference) => void;
};

type Phase = 'idle' | 'connecting' | 'ready' | 'error';

// Localized text for attributes that cannot render a Translation component
// (aria-labels). Falls back to English when the catalog has no entry yet.
function useLabel(key: string, fallback: string): string {
  const { t } = useTranslation();
  const translated = t(key);
  return translated === key ? fallback : translated;
}

export const WebRTCPlayer: FC<WebRTCPlayerProps> = ({
  whepUrl,
  variants,
  online,
  autoplay = 'off',
  initiallyMuted = false,
  title,
  className,
  iceServers,
  onFallback,
  onReady,
  sessionFactory,
  statsEndpoint,
  statsIntervalMs,
  enableStats = true,
  transport = 'auto',
  webrtcAvailable = true,
  onTransportChange = () => {},
}) => {
  const containerRef = useRef<HTMLDivElement | null>(null);
  const videoRef = useRef<HTMLVideoElement | null>(null);
  const sessionRef = useRef<WHEPSessionHandle | null>(null);
  const statsRef = useRef<WebRTCStatsBeacon | null>(null);
  const mutedByAutoplayRef = useRef(false);
  const suppressVolumePersistRef = useRef(false);
  const startedMutedByViewerRef = useRef(false);
  const onFallbackRef = useRef(onFallback);
  const onReadyRef = useRef(onReady);
  const runtimeReconnectsRef = useRef(0);
  const lastCatchUpReconnectAtRef = useRef(0);
  const resumeOnReconnectRef = useRef<{
    play: boolean;
    muted: boolean;
    volume: number;
  } | null>(null);
  const clockSkew = useAtomValue(clockSkewAtom);
  const clockSkewRef = useRef<number>(Number(clockSkew) || 0);
  useEffect(() => {
    clockSkewRef.current = Number(clockSkew) || 0;
  }, [clockSkew]);

  const [phase, setPhase] = useState<Phase>('idle');
  // The heartbeat keeps the viewer count accurate and reports what only the
  // player can know: the quality it settled on and the latency it experiences.
  const reporter = useRef<ViewerReporter | null>(null);
  const clientConfigService = useContext(ClientConfigServiceContext);
  // Read at connect time rather than listed as an effect dependency: a changed
  // ICE server list applies to the next connection (reconnect, quality switch)
  // without tearing down a session that is playing fine.
  const iceServersRef = useRef(iceServers);
  useEffect(() => {
    iceServersRef.current = iceServers;
  }, [iceServers]);
  const [errorMessage, setErrorMessage] = useState<string>('');
  const [isPlaying, setIsPlaying] = useState(false);
  // Buffering is tracked the same way the HLS player tracks it, so a stalled
  // WebRTC playback shows the same spinner instead of looking frozen.
  const [buffering, setBuffering] = useState(false);
  const [isBehindLive, setIsBehindLive] = useState(false);

  const [isMuted, setIsMuted] = useState(false);
  const [volume, setVolume] = useState(1);
  const [bigUnmuteVisible, setBigUnmuteVisible] = useState(false);
  // selectedVariant is the viewer's explicit menu choice (null = Auto).
  // autoFallbackVariant is an internal Auto downgrade chosen on sustained loss
  // so the UI keeps showing "Auto (<active>)" instead of overwriting the choice.
  const [selectedVariant, setSelectedVariant] = useState<number | null>(null);
  const [autoFallbackVariant, setAutoFallbackVariant] = useState<number | null>(null);
  const autoRecoveryDelayRef = useRef(AUTO_QUALITY_RECOVERY_INITIAL_MS);
  const [retryToken, setRetryToken] = useState(0);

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
  const effectiveVariant =
    selectedVariant ??
    autoFallbackVariant ??
    (preferLowInitial ? (chooseEncodedWebRTCVariant(variants)?.index ?? null) : null);

  const [fullscreen, setFullscreen] = useState(false);
  const [latencyEnabled, setLatencyEnabled] = useState(
    () => getLocalStorage(LATENCY_STORAGE_KEY) === 'true',
  );
  const [statsOpen, setStatsOpen] = useState(false);
  // The container follows the decoded picture so no letterboxing (and no black
  // bars) can appear at any viewport size.
  const [aspectRatio, setAspectRatio] = useState('16 / 9');
  const [stats, setStats] = useState<StatsSnapshot>(() => makeEmptyStats(true));
  const [sparklines, setSparklines] = useState<SparklineState>({ video: [], audio: [] });

  // Kept in English on purpose: this is an action hint, not a translated label.
  const unmuteLabel = 'Unmute';
  const retryLabel = useLabel(Localization.Frontend.Player.retry, 'Retry');

  // WebRTC exposes the same quality ladder HLS has; "Auto" lets the server pick
  // the default variant, while an explicit row pins a WHEP variant. Selecting a
  // row reconnects the WHEP session with ?variant=<index>.
  const qualityOptions = (variants || []).map(variant => ({
    id: String(variant.index),
    name: variant.name,
  }));
  const selectedQuality = selectedVariant === null ? 'auto' : String(selectedVariant);
  const selectedVariantRef = useRef(selectedVariant);
  useEffect(() => {
    selectedVariantRef.current = selectedVariant;
  }, [selectedVariant]);

  // The heartbeat reports the quality by name, not by index: "1080p60@6Mbps" is
  // what an operator recognises in the viewer table.
  const qualityLabelRef = useRef('auto');
  // The rendition the session is actually served. Kept in a ref as well so the
  // stats builder, created once per panel session, does not read a stale value.
  const [activeVariantName, setActiveVariantName] = useState('');
  const activeVariantNameRef = useRef('');
  useEffect(() => {
    if (selectedVariant === null) {
      qualityLabelRef.current = 'auto';

      return;
    }

    const variant = (variants || []).find(item => item.index === selectedVariant);
    qualityLabelRef.current = variant?.name ?? String(selectedVariant);
  }, [selectedVariant, variants]);

  // The heartbeat keeps the viewer count accurate and reports what only the
  // player can know: the quality it settled on and the latency it experiences.
  useEffect(() => {
    if (phase !== 'ready') {
      reporter.current?.stop();

      return undefined;
    }

    if (!reporter.current) {
      reporter.current = new ViewerReporter(async () => ({
        protocol: 'webrtc' as const,
        // Report the rendition, not the word auto: prefer the server-announced
        // active variant name, then explicit selection, then structured height
        // match (falling back to name match only when height metadata is absent).
        quality: (() => {
          if (activeVariantNameRef.current) {
            return activeVariantNameRef.current;
          }
          if (qualityLabelRef.current && qualityLabelRef.current !== 'auto') {
            return qualityLabelRef.current;
          }

          const height = videoRef.current?.videoHeight;
          const matched = height
            ? (variants || []).find(variant => variant.height === height) ||
              (variants || []).find(
                variant =>
                  typeof variant.name === 'string' && variant.name.includes(String(height)),
              )
            : undefined;

          return matched?.name || qualityLabelRef.current;
        })(),
        latencyMs: await webrtcLatencyMs(sessionRef.current?.pc ?? null),
        resolution: videoResolution(videoRef.current),
      }));
    }
    reporter.current.start();

    return () => reporter.current?.stop();
  }, [phase]);

  useEffect(() => {
    onFallbackRef.current = onFallback;
    onReadyRef.current = onReady;
  }, [onFallback, onReady]);

  // Persist volume the same way the video.js player does so the viewer's
  // preference survives a protocol switch.
  useEffect(() => {
    const savedVolume = getLocalStorage(PLAYER_VOLUME);
    startedMutedByViewerRef.current = savedVolume !== null && Number(savedVolume) === 0;
  }, []);

  useEffect(() => {
    const onFullscreenChange = () => {
      const doc = document as Document & { webkitFullscreenElement?: Element | null };
      setFullscreen(Boolean(doc.fullscreenElement || doc.webkitFullscreenElement));
    };
    // iOS Safari only implements webkitEnterFullscreen on the video element, which
    // fires its own events and never sets document.fullscreenElement.
    const onWebkitBegin = () => setFullscreen(true);
    const onWebkitEnd = () => setFullscreen(false);
    document.addEventListener('fullscreenchange', onFullscreenChange);
    document.addEventListener('webkitfullscreenchange', onFullscreenChange);
    videoRef.current?.addEventListener('webkitbeginfullscreen', onWebkitBegin);
    videoRef.current?.addEventListener('webkitendfullscreen', onWebkitEnd);

    const video = videoRef.current;

    return () => {
      document.removeEventListener('fullscreenchange', onFullscreenChange);
      document.removeEventListener('webkitfullscreenchange', onFullscreenChange);
      video?.removeEventListener('webkitbeginfullscreen', onWebkitBegin);
      video?.removeEventListener('webkitendfullscreen', onWebkitEnd);
    };
  }, []);

  const updateBigUnmute = useCallback(() => {
    const video = videoRef.current;
    if (!video) {
      setBigUnmuteVisible(false);
      return;
    }
    setBigUnmuteVisible(
      // Show the notice whenever playback is running and audio is off; the
      // autoplay-only condition meant a later manual mute showed nothing.
      !video.paused && (video.muted || video.volume === 0),
    );
  }, []);

  const handleVolumeChange = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    setIsMuted(video.muted || video.volume === 0);
    setVolume(video.volume);
    if (!video.muted && video.volume > 0) {
      mutedByAutoplayRef.current = false;
    }
    // Do not overwrite the viewer's persisted volume with 0 when browser
    // autoplay policy or initiallyMuted programmatically mutes playback.
    if (!suppressVolumePersistRef.current && !(video.muted && mutedByAutoplayRef.current)) {
      setLocalStorage(PLAYER_VOLUME, video.muted ? 0 : video.volume);
    }
    updateBigUnmute();
  }, [updateBigUnmute]);

  const attemptAutoplay = useCallback(
    async (isCancelled: () => boolean = () => false) => {
      const video = videoRef.current;
      if (!video || isCancelled()) return;

      const savedVolume = getLocalStorage(PLAYER_VOLUME);
      const saved = savedVolume !== null ? Number(savedVolume) : NaN;
      suppressVolumePersistRef.current = true;
      try {
        video.volume = Number.isFinite(saved) && saved > 0 ? saved : 1;
        video.muted = initiallyMuted || startedMutedByViewerRef.current;
        if (initiallyMuted && !startedMutedByViewerRef.current) {
          mutedByAutoplayRef.current = true;
        }
      } finally {
        suppressVolumePersistRef.current = false;
      }

      const mode = autoplayModeForSetting(autoplay, {
        prefersReducedMotion:
          typeof window.matchMedia === 'function'
            ? window.matchMedia('(prefers-reduced-motion: reduce)').matches
            : false,
        saveData:
          (navigator as Navigator & { connection?: { saveData?: boolean } }).connection
            ?.saveData === true,
        startsInaudible: video.muted || video.volume === 0,
      });

      if (mode === false) {
        return;
      }

      if (mode === 'play') {
        if (video.muted || video.volume === 0) return;
        try {
          await video.play();
        } catch {
          // Browser blocked audible autoplay; stay paused.
        }
        return;
      }

      try {
        await video.play();
      } catch (playErr) {
        if (isCancelled() || (playErr as Error)?.name === 'AbortError') {
          return;
        }
        if (video.muted) {
          try {
            await video.play();
          } catch {
            // Autoplay blocked entirely.
          }
          return;
        }
        suppressVolumePersistRef.current = true;
        mutedByAutoplayRef.current = !startedMutedByViewerRef.current;
        try {
          video.muted = true;
        } finally {
          suppressVolumePersistRef.current = false;
        }
        try {
          await video.play();
        } catch {
          // Autoplay blocked entirely.
        }
      }
      if (!isCancelled()) {
        updateBigUnmute();
      }
    },
    [autoplay, initiallyMuted, updateBigUnmute],
  );

  // A configuration refresh can remove the selected or fallback variant; fall
  // back to default Auto instead of connecting to a nonexistent WHEP variant.
  useEffect(() => {
    if (selectedVariant !== null && !(variants || []).some(v => v.index === selectedVariant)) {
      setSelectedVariant(null);
    }
    if (
      autoFallbackVariant !== null &&
      !(variants || []).some(v => v.index === autoFallbackVariant)
    ) {
      setAutoFallbackVariant(null);
    }
  }, [variants, selectedVariant, autoFallbackVariant]);

  // Reset automatic fallback when the stream restarts or the WHEP URL changes
  // so a fresh broadcast starts back at the top rendition.
  useEffect(() => {
    setAutoFallbackVariant(null);
    autoRecoveryDelayRef.current = AUTO_QUALITY_RECOVERY_INITIAL_MS;
  }, [whepUrl, online]);

  // Auto used to stay on the lower rendition until the page was reloaded, so a
  // single burst of loss cost the viewer quality for the rest of the stream.
  // After a sustained loss-free period it now returns to the top rendition. The
  // required clean period doubles after every attempt, so a connection that
  // really cannot carry the higher rendition settles instead of oscillating.
  useEffect(() => {
    if (!online || phase !== 'ready' || selectedVariant !== null || autoFallbackVariant === null) {
      return undefined;
    }

    let cancelled = false;
    let previous: VideoInboundTotals | null = null;
    let cleanSinceMs: number | null = null;
    const timer = window.setInterval(async () => {
      const session = sessionRef.current;
      if (!session) return;
      try {
        const totals = await collectVideoInboundTotals(session.pc);
        if (cancelled || selectedVariantRef.current !== null) return;
        if (previous) {
          const lossPct = packetLossPctFor(previous, totals);
          const now = Date.now();
          if (lossPct === null || lossPct > AUTO_QUALITY_SWITCH_LOSS_PCT) {
            cleanSinceMs = null;
          } else {
            cleanSinceMs = cleanSinceMs ?? now;
            if (now - cleanSinceMs >= autoRecoveryDelayRef.current) {
              autoRecoveryDelayRef.current = Math.min(
                autoRecoveryDelayRef.current * 2,
                AUTO_QUALITY_RECOVERY_MAX_MS,
              );
              setAutoFallbackVariant(null);
              return;
            }
          }
        }
        previous = totals;
      } catch {
        // Stats are best-effort; stay on the current rendition.
      }
    }, AUTO_QUALITY_SAMPLE_INTERVAL_MS);

    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [online, phase, selectedVariant, autoFallbackVariant]);

  // Auto keeps the highest rendition while it is healthy. If video packet loss
  // stays above the threshold, step down to the next lower encoded tier while
  // keeping the menu selection in Auto ("Auto (<active>)"). An explicit user
  // quality choice is never overridden.
  useEffect(() => {
    if (!online || phase !== 'ready' || selectedVariant !== null) {
      return undefined;
    }

    let cancelled = false;
    let previous: VideoInboundTotals | null = null;
    let consecutiveBadSamples = 0;
    const timer = window.setInterval(async () => {
      const session = sessionRef.current;
      if (!session) return;
      const nextLower = chooseNextLowerWebRTCVariant(variants, session.variantIndex);
      if (!nextLower || session.variantIndex === nextLower.index) return;
      try {
        const totals = await collectVideoInboundTotals(session.pc);
        if (cancelled || selectedVariantRef.current !== null) return;
        if (previous) {
          const lossPct = packetLossPctFor(previous, totals);
          const receivedDelta = totals.packetsReceived - previous.packetsReceived;
          if (lossPct !== null && receivedDelta >= 30) {
            if (lossPct > AUTO_QUALITY_SWITCH_LOSS_PCT) {
              consecutiveBadSamples += 1;
            } else {
              consecutiveBadSamples = 0;
            }
            if (consecutiveBadSamples >= AUTO_QUALITY_SWITCH_SAMPLES) {
              setAutoFallbackVariant(nextLower.index);
              return;
            }
          }
        }
        previous = totals;
      } catch {
        // Stats are best-effort; leave the session untouched.
      }
    }, AUTO_QUALITY_SAMPLE_INTERVAL_MS);

    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [online, phase, selectedVariant, autoFallbackVariant, variants]);

  // Reset automatic reconnect budget when the target session changes.
  useEffect(() => {
    runtimeReconnectsRef.current = 0;
  }, [whepUrl, online, effectiveVariant]);

  // Attach/detach the peer connection session. Runs on URL/variant/online
  // changes and tears the previous session down before reconnecting.
  useEffect(() => {
    const video = videoRef.current;
    const sessionFactoryImpl = sessionFactory || connectWHEP;

    if (!online || !whepUrl) {
      sessionRef.current = null;
      activeVariantNameRef.current = '';
      setActiveVariantName('');
      resumeOnReconnectRef.current = null;
      if (video) video.srcObject = null;
      setPhase('idle');
      setIsPlaying(false);
      return () => {};
    }

    const controller = new AbortController();
    let cancelled = false;
    let disconnectHandled = false;
    let disconnectTimer: ReturnType<typeof setTimeout> | null = null;
    let localSession: WHEPSessionHandle | null = null;
    const removeConnectionListeners: Array<() => void> = [];

    const clearDisconnectTimer = () => {
      if (disconnectTimer !== null) {
        clearTimeout(disconnectTimer);
        disconnectTimer = null;
      }
    };

    const detachConnectionListeners = () => {
      clearDisconnectTimer();
      while (removeConnectionListeners.length > 0) {
        const remove = removeConnectionListeners.pop();
        remove?.();
      }
    };

    const handleRuntimeDisconnect = (reason: string) => {
      if (cancelled || disconnectHandled) return;
      disconnectHandled = true;
      detachConnectionListeners();

      if (runtimeReconnectsRef.current < MAX_RUNTIME_RECONNECTS) {
        if (video) {
          resumeOnReconnectRef.current = {
            play: !video.paused,
            muted: video.muted,
            volume: video.volume,
          };
        }
        runtimeReconnectsRef.current += 1;
        setRetryToken(token => token + 1);
        return;
      }

      statsRef.current?.stop();
      statsRef.current = null;
      if (video) {
        video.srcObject = null;
      }
      if (localSession) {
        const closing = localSession;
        localSession = null;
        closing.close();
        void closing.deleteSession();
      }
      sessionRef.current = null;
      activeVariantNameRef.current = '';
      setActiveVariantName('');
      setBuffering(false);
      setIsPlaying(false);
      setPhase('error');
      setErrorMessage(reason);

      const whepError = new WHEPError('network', reason);
      if (onFallbackRef.current) {
        onFallbackRef.current(whepError);
      } else {
        console.warn('WebRTC playback lost:', whepError.code, whepError.message);
      }
    };

    const handleWaiting = () => setBuffering(true);
    const handleCanPlay = () => setBuffering(false);

    const handlePlaying = () => {
      setBuffering(false);
      setIsPlaying(true);
      setPhase('ready');
      updateBigUnmute();
    };
    const handlePause = () => {
      // A pause during a stall would otherwise leave the spinner up forever.
      setBuffering(false);
      setIsPlaying(false);
      updateBigUnmute();
    };

    setPhase('connecting');
    setErrorMessage('');
    setIsPlaying(false);
    setStats(prev => ({ ...prev, collecting: true }));
    setSparklines({ video: [], audio: [] });

    const connect = (currentIceServers: WHEPIceServer[] | undefined) =>
      sessionFactoryImpl({
        whepUrl,
        variantIndex: effectiveVariant,
        iceServers: currentIceServers,
        signal: controller.signal,
      });
    // Only servers with (short-lived) credentials need a fresh read; otherwise
    // connect straight away.
    const sessionPromise = hasIceCredentials(iceServersRef.current)
      ? freshIceServers(iceServersRef.current, async () => {
          const config = await clientConfigService.getConfig();
          return config?.webrtc?.iceServers;
        }).then(currentIceServers => {
          if (cancelled) {
            throw new WHEPError('network', 'WHEP request was aborted');
          }
          return connect(currentIceServers);
        })
      : connect(iceServersRef.current);

    sessionPromise
      .then(async session => {
        if (cancelled) {
          // The caller has already moved on, so close the local connection
          // synchronously first; nothing else will close this session.
          session.close();
          void session.deleteSession();
          return;
        }
        localSession = session;
        sessionRef.current = session;

        // Monitor ICE, peer connection and remote track lifecycle so a mid-stream
        // drop (network switch, NAT timeout, or server-side variant withdrawal)
        // recovers via reconnect or HLS fallback instead of freezing forever.
        const { pc } = session;
        if (pc && typeof pc.addEventListener === 'function') {
          const evaluateConnectionState = () => {
            if (cancelled || disconnectHandled) return;
            const { iceConnectionState: iceState, connectionState: connState } = pc;
            if (
              iceState === 'failed' ||
              iceState === 'closed' ||
              connState === 'failed' ||
              connState === 'closed'
            ) {
              handleRuntimeDisconnect('WebRTC connection lost');
              return;
            }
            if (iceState === 'disconnected' || connState === 'disconnected') {
              setBuffering(true);
              if (disconnectTimer === null) {
                disconnectTimer = setTimeout(() => {
                  disconnectTimer = null;
                  if (cancelled || disconnectHandled) return;
                  const { iceConnectionState: currentIce, connectionState: currentConn } = pc;
                  const iceHealthy = currentIce === 'connected' || currentIce === 'completed';
                  const connHealthy = !currentConn || currentConn === 'connected';
                  if (!iceHealthy || !connHealthy) {
                    handleRuntimeDisconnect('WebRTC connection timed out');
                  }
                }, ICE_DISCONNECT_GRACE_MS);
              }
              return;
            }
            const iceHealthy = iceState === 'connected' || iceState === 'completed';
            const connHealthy = !connState || connState === 'connected';
            if (iceHealthy && connHealthy) {
              clearDisconnectTimer();
              setBuffering(false);
            }
          };

          pc.addEventListener('iceconnectionstatechange', evaluateConnectionState);
          pc.addEventListener('connectionstatechange', evaluateConnectionState);
          removeConnectionListeners.push(() => {
            pc.removeEventListener('iceconnectionstatechange', evaluateConnectionState);
            pc.removeEventListener('connectionstatechange', evaluateConnectionState);
          });
          evaluateConnectionState();
          if (cancelled || disconnectHandled) return;
        }

        if (session.stream && typeof session.stream.getTracks === 'function') {
          session.stream.getTracks().forEach(track => {
            if (track.kind !== 'video') return;
            if (track.readyState === 'ended') {
              handleRuntimeDisconnect('WebRTC video track ended');
              return;
            }
            if (typeof track.addEventListener !== 'function') return;
            const onTrackEnded = () => {
              handleRuntimeDisconnect('WebRTC video track ended');
            };
            track.addEventListener('ended', onTrackEnded);
            removeConnectionListeners.push(() => {
              track.removeEventListener('ended', onTrackEnded);
            });
          });
          if (cancelled || disconnectHandled) return;
        }

        // The server picks the variant when the selection is auto; name it so
        // the menu and the viewer table show the real rendition.
        if (session.variantIndex !== null && session.variantIndex !== undefined) {
          const negotiated = (variants || []).find(item => item.index === session.variantIndex);
          if (negotiated?.name) {
            qualityLabelRef.current = negotiated.name;
            activeVariantNameRef.current = negotiated.name;
            setActiveVariantName(negotiated.name);
          }
        }

        if (video) {
          video.srcObject = session.stream;
          video.addEventListener('playing', handlePlaying);
          video.addEventListener('pause', handlePause);
          video.addEventListener('waiting', handleWaiting);
          video.addEventListener('canplay', handleCanPlay);
          video.addEventListener('seeked', handleCanPlay);
          video.addEventListener('volumechange', handleVolumeChange);
        }

        setPhase('ready');
        onReadyRef.current?.(session);

        if (enableStats) {
          // The server keys sessions by the bare resource id; the WHEP client
          // exposes the full Location path. Reporting the path made every
          // beacon 404 (and logged a console error), so send only the id.
          const sessionId =
            session.sessionUrl.split('/').filter(Boolean).pop() || session.sessionUrl;
          statsRef.current = startWebRTCStatsBeacon({
            pc: session.pc,
            sessionId,
            getToken: currentAccessToken,
            intervalMs: statsIntervalMs ?? 2000,
            endpoint: statsEndpoint,
          });
        }

        const resumeState = resumeOnReconnectRef.current;
        resumeOnReconnectRef.current = null;
        if (resumeState && video) {
          suppressVolumePersistRef.current = true;
          try {
            video.volume = Number.isFinite(resumeState.volume) ? resumeState.volume : 1;
            video.muted = resumeState.muted;
          } finally {
            suppressVolumePersistRef.current = false;
          }
          handleVolumeChange();
          if (resumeState.play) {
            try {
              await video.play();
            } catch (playErr) {
              if (cancelled || (playErr as Error)?.name === 'AbortError') {
                return;
              }
              if (!video.muted) {
                suppressVolumePersistRef.current = true;
                mutedByAutoplayRef.current = true;
                try {
                  video.muted = true;
                } finally {
                  suppressVolumePersistRef.current = false;
                }
                try {
                  await video.play();
                } catch {
                  // Playback blocked by browser policy.
                }
              }
            }
            if (!cancelled) {
              updateBigUnmute();
            }
          }
        } else {
          try {
            await attemptAutoplay(() => cancelled);
          } catch {
            // Autoplay failure is not a playback failure; the viewer can press play.
          }
        }
      })
      .catch((error: unknown) => {
        if (cancelled) return;
        const whepError =
          error instanceof WHEPError
            ? error
            : new WHEPError('signaling', (error as Error)?.message || 'WebRTC playback failed');
        setPhase('error');
        setErrorMessage(whepError.message);
        setIsPlaying(false);
        // Expected playback failures are not errors worth a console.error:
        // the container falls back to HLS on them.
        if (onFallbackRef.current) {
          onFallbackRef.current(whepError);
        } else {
          console.warn('WebRTC playback failed:', whepError.code, whepError.message);
        }
      });

    return () => {
      cancelled = true;
      controller.abort();
      detachConnectionListeners();
      statsRef.current?.stop();
      statsRef.current = null;
      if (video) {
        video.removeEventListener('playing', handlePlaying);
        video.removeEventListener('pause', handlePause);
        video.removeEventListener('waiting', handleWaiting);
        video.removeEventListener('canplay', handleCanPlay);
        video.removeEventListener('seeked', handleCanPlay);
        video.removeEventListener('volumechange', handleVolumeChange);
        video.srcObject = null;
      }
      if (localSession) {
        localSession.close();
        void localSession.deleteSession();
      }
      sessionRef.current = null;
      activeVariantNameRef.current = '';
      setActiveVariantName('');
    };
    // The effect intentionally re-runs only for connection-relevant inputs.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [whepUrl, online, effectiveVariant, retryToken, sessionFactory]);

  // Minimize latency applies real receiver-side playout limits. Setting
  // jitterBufferTarget (Chrome) and playoutDelayHint (Firefox/older Chrome) to
  // 0 asks the browser for the minimum possible receiver playout delay instead
  // of imposing an artificial floor, while null restores browser defaults when
  // disabled. The stepped catch-up loop gently speeds playback up (1.05x/1.1x)
  // if the receiver buffer still drifts behind live.
  useEffect(() => {
    if (phase !== 'ready') {
      return undefined;
    }
    const session = sessionRef.current;
    if (!session) {
      return undefined;
    }
    const applyReceiverLatencyTargets = (active: WHEPSessionHandle | null) => {
      if (!active || typeof active.pc.getReceivers !== 'function') return;
      const receivers = active.pc.getReceivers() as (RTCRtpReceiver & {
        jitterBufferTarget?: number | null;
        playoutDelayHint?: number | null;
      })[];
      receivers.forEach(receiver => {
        try {
          if ('jitterBufferTarget' in receiver) {
            receiver.jitterBufferTarget = latencyEnabled ? 0 : null;
          }
        } catch {
          // Not supported by this browser.
        }
        try {
          if ('playoutDelayHint' in receiver) {
            receiver.playoutDelayHint = latencyEnabled ? 0 : null;
          }
        } catch {
          // Not supported by this browser.
        }
      });
    };
    applyReceiverLatencyTargets(session);

    let timer: ReturnType<typeof setInterval> | null = null;
    let lateSamples = 0;
    let bloatedBufferSamples = 0;
    // The catch-up loop compares adjacent samples, so it keeps the previous one. The interval
    // jitter-buffer figure is a delta, and handing over no baseline made it fall back to the
    // session average, which reacts far too slowly to steer playback.
    let previousSample: ReturnType<typeof collectWebRTCStatsPanel>['bytes'] | null = null;
    // Samples belong to one session. A switch starts a fresh window instead of comparing the new
    // session against the old one's last sample.
    let sampledSession = session;
    // A getStats() result that lands after the loop stopped must not steer playback: cancelled
    // covers teardown (unmount, low latency turned off, variant change) and the session identity
    // check covers a switch that happened while a sample was in flight.
    let cancelled = false;
    // At most one getStats() may be outstanding. A report that takes longer than the interval must
    // not queue up samples describing a moment that has already passed; the flag is released when
    // the sample succeeds, fails, or is discarded as stale.
    let sampling = false;

    const handleVisibilityChange = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
        applyReceiverLatencyTargets(sessionRef.current);
        previousSample = null;
        lateSamples = 0;
        bloatedBufferSamples = 0;
      }
    };

    if (latencyEnabled) {
      if (typeof document !== 'undefined') {
        document.addEventListener('visibilitychange', handleVisibilityChange);
      }
      timer = setInterval(() => {
        const video = videoRef.current;
        const activeSession = sessionRef.current;
        if (!video || !activeSession || video.paused) return;
        if (activeSession !== sampledSession) {
          sampledSession = activeSession;
          previousSample = null;
          lateSamples = 0;
          bloatedBufferSamples = 0;
          setIsBehindLive(false);
          applyReceiverLatencyTargets(activeSession);
        }
        if (sampling) return;
        sampling = true;
        void activeSession.pc
          .getStats()
          .then(report => {
            sampling = false;
            if (cancelled || sessionRef.current !== activeSession) return;
            const { sample, bytes } = collectWebRTCStatsPanel(
              report,
              previousSample,
              clockSkewRef.current,
            );
            previousSample = bytes;
            const liveLatency = sample.liveLatencySeconds;
            const receiverBuffer =
              typeof sample.jitterBufferSeconds === 'number' &&
              Number.isFinite(sample.jitterBufferSeconds)
                ? sample.jitterBufferSeconds
                : null;

            if (receiverBuffer !== null) {
              if (receiverBuffer >= WEBRTC_CATCHUP_BUFFER_RESET_S) {
                setIsBehindLive(true);
              } else if (receiverBuffer < 1.0) {
                setIsBehindLive(false);
              }
            }

            if (
              (receiverBuffer !== null && receiverBuffer > 0.35) ||
              (liveLatency !== null && liveLatency > 0.5)
            ) {
              // Re-assert minimum playout targets so adaptive jitter growth
              // or late-attached tracks keep targeting the live edge.
              applyReceiverLatencyTargets(activeSession);
            }

            // Reconnect only when the browser's own receiver jitter buffer is
            // genuinely bloated (immune to upstream SRT delay and clock skew).
            if (receiverBuffer !== null && receiverBuffer >= WEBRTC_CATCHUP_BUFFER_THRESHOLD_S) {
              bloatedBufferSamples += 1;
              const visible =
                typeof document === 'undefined' || document.visibilityState === 'visible';
              const nowMs = Date.now();
              if (
                bloatedBufferSamples >= WEBRTC_CATCHUP_SUSTAINED_SAMPLES &&
                visible &&
                nowMs - lastCatchUpReconnectAtRef.current >= WEBRTC_CATCHUP_COOLDOWN_MS
              ) {
                bloatedBufferSamples = 0;
                lastCatchUpReconnectAtRef.current = nowMs;
                runtimeReconnectsRef.current = 0;
                resumeOnReconnectRef.current = {
                  play: !video.paused,
                  muted: video.muted,
                  volume: video.volume,
                };
                setIsBehindLive(false);
                setRetryToken(token => token + 1);
                return;
              }
            } else if (receiverBuffer !== null && receiverBuffer < WEBRTC_CATCHUP_BUFFER_RESET_S) {
              bloatedBufferSamples = 0;
            }

            if (liveLatency === null) return;
            if (liveLatency > 1.0) {
              lateSamples += 1;
              if (lateSamples >= 2 && video.playbackRate !== 1.1) {
                video.playbackRate = 1.1;
              }
            } else if (liveLatency > 0.5) {
              lateSamples += 1;
              if (lateSamples >= 2 && video.playbackRate !== 1.05) {
                video.playbackRate = 1.05;
              }
            } else if (liveLatency < 0.3) {
              lateSamples = 0;
              if (video.playbackRate > 1) video.playbackRate = 1;
            }
          })
          .catch(() => {
            // A failed sample is not a reason to touch playback, but it must release the slot.
            sampling = false;
          });
      }, 1000);
    }

    return () => {
      cancelled = true;
      sampling = false;
      previousSample = null;
      lateSamples = 0;
      bloatedBufferSamples = 0;
      setIsBehindLive(false);
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', handleVisibilityChange);
      }
      if (timer) clearInterval(timer);
      const video = videoRef.current;
      if (video && video.playbackRate !== 1) video.playbackRate = 1;
    };
  }, [latencyEnabled, phase, effectiveVariant]);

  // Sample WebRTC stats at 1 Hz while the Stats for nerds panel is open.
  useEffect(() => {
    if (!statsOpen || phase !== 'ready') {
      return undefined;
    }
    let cancelled = false;
    let previousBytes: ReturnType<typeof collectWebRTCStatsPanel>['bytes'] | null = null;
    setSparklines({ video: [], audio: [] });
    const sample = async () => {
      const session = sessionRef.current;
      if (!session) return;
      try {
        const report = await session.pc.getStats();
        if (cancelled) return;
        const { sample: panelSample, bytes } = collectWebRTCStatsPanel(
          report,
          previousBytes,
          clockSkewRef.current,
        );
        previousBytes = bytes;
        const video = videoRef.current;
        const volumeInfo = formatVolume(video?.volume ?? 1, Boolean(video?.muted));
        // Current / Optimal Res: WxH@<fps>fps when a plausible frame rate is
        // known (reference formatting); Live Mode shows the selected ICE
        // transport (WebRTC-U for UDP / WebRTC-T for TCP).
        const fps = plausibleFrameRate(panelSample.framesPerSecond);
        const rawResolution = formatWebRTCResolution(
          panelSample.frameWidth,
          panelSample.frameHeight,
          fps,
        );
        const resolution = rawResolution === 'N/A' ? '—' : rawResolution;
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
          ? Math.round(video.clientWidth * dpr) + 'x' + Math.round(video.clientHeight * dpr)
          : resolution;
        const viewportFrames = formatViewportFrames(
          viewportWidth,
          viewportHeight,
          panelSample.framesDropped,
          panelSample.framesDecoded,
        );
        setStats({
          collecting: false,
          isWebRTC: true,
          streamId: 'WHEP / MediaStream',
          viewport: viewportFrames,
          frames: viewportFrames,
          resolution,
          optimalResolution,
          volume: volumeInfo.volume,
          normalizedVolume: volumeInfo.normalizedVolume,
          codecs:
            (panelSample.videoCodec || 'H.264') +
            ' / ' +
            (panelSample.audioCodec || 'OPUS') +
            ' (WebRTC)',
          sdp: summarizeSDP(session.pc.remoteDescription?.sdp),
          qualityName: (() => {
            if (selectedVariant !== null) {
              return (
                (variants || []).find(v => v.index === selectedVariant)?.name ||
                String(selectedVariant)
              );
            }

            // Same shape as the HLS player so the panel reads the same for both.
            const active = activeVariantNameRef.current;
            if (active) return 'Auto (' + active + ')';

            return 'Auto';
          })(),
          videoBitrateKbps: panelSample.videoBitrateKbps,
          audioBitrateKbps: panelSample.audioBitrateKbps,
          connectionSpeedKbps: panelSample.connectionSpeedKbps,
          rttMs: panelSample.rttMs,
          jitterMs: panelSample.jitterMs,
          packetsLost: panelSample.packetsLost,
          packetsReceived: panelSample.packetsReceived,
          bufferSeconds: panelSample.jitterBufferSeconds,
          liveLatencySeconds: panelSample.liveLatencySeconds,
          liveMode: webRTCLiveMode(panelSample.transport),
          date: new Date().toLocaleString(),
        });
        setSparklines(current => ({
          video:
            panelSample.videoBitrateKbps !== null
              ? pushSparkline(current.video, panelSample.videoBitrateKbps)
              : current.video,
          audio:
            panelSample.audioBitrateKbps !== null
              ? pushSparkline(current.audio, panelSample.audioBitrateKbps)
              : current.audio,
        }));
      } catch {
        // getStats can fail while the peer connection is closing.
      }
    };
    void sample();
    const timer = setInterval(() => void sample(), 1000);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [statsOpen, phase, selectedVariant, variants]);

  // Keep the player box in sync with the decoded picture.
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return undefined;
    const sync = () => setAspectRatio(videoAspectRatio(video.videoWidth, video.videoHeight));
    sync();
    video.addEventListener('loadedmetadata', sync);
    video.addEventListener('resize', sync);
    return () => {
      video.removeEventListener('loadedmetadata', sync);
      video.removeEventListener('resize', sync);
    };
  }, [phase]);

  const togglePlayback = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    if (video.paused) {
      video.play().catch(() => {});
    } else {
      video.pause();
    }
  }, []);

  const toggleMute = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    if (video.muted || video.volume === 0) {
      mutedByAutoplayRef.current = false;
      video.muted = false;
      if (video.volume === 0) {
        const saved = Number(getLocalStorage(PLAYER_VOLUME));
        video.volume = saved > 0 ? saved : AUTOPLAY_FALLBACK_VOLUME;
      }
    } else {
      video.muted = true;
    }
    handleVolumeChange();
  }, [handleVolumeChange]);

  const setPlayerVolume = useCallback(
    (next: number) => {
      const video = videoRef.current;
      if (!video) return;
      video.muted = false;
      video.volume = Math.max(0, Math.min(1, next));
      handleVolumeChange();
    },
    [handleVolumeChange],
  );

  const toggleFullScreen = useCallback(() => {
    const doc = document as Document & {
      webkitFullscreenElement?: Element | null;
      webkitExitFullscreen?: () => Promise<void> | void;
    };
    const container = containerRef.current;
    const video = videoRef.current;
    if (doc.fullscreenElement || doc.webkitFullscreenElement) {
      if (doc.exitFullscreen) {
        doc.exitFullscreen().catch(() => {});
      } else if (doc.webkitExitFullscreen) {
        Promise.resolve(doc.webkitExitFullscreen()).catch(() => {});
      }
      return;
    }
    // Prefer container fullscreen so PlayerControls and Stats for nerds stay
    // visible in macOS/iPadOS Safari and desktop browsers; only fall back to
    // native video fullscreen on iOS Safari where container fullscreen is absent.
    const target = (container || video) as
      (HTMLElement & { webkitRequestFullscreen?: () => Promise<void> | void }) | null;
    if (target?.requestFullscreen) {
      target.requestFullscreen().catch(() => {});
      return;
    }
    if (target?.webkitRequestFullscreen) {
      Promise.resolve(target.webkitRequestFullscreen()).catch(() => {});
      return;
    }
    const videoElement = video as
      (HTMLVideoElement & { webkitEnterFullscreen?: () => void }) | null;
    if (videoElement?.webkitEnterFullscreen) {
      videoElement.webkitEnterFullscreen();
    }
  }, []);

  const togglePip = useCallback(() => {
    const video = videoRef.current as
      | (HTMLVideoElement & {
          webkitPresentationMode?: string;
          webkitSupportsPresentationMode?: (mode: string) => boolean;
          webkitSetPresentationMode?: (mode: string) => void;
        })
      | null;
    if (!video) return;
    // Safari uses the WebKit presentation-mode API instead of the standard
    // requestPictureInPicture API. The toggle has to look at the current mode:
    // asking whether picture-in-picture is *supported* is always true, so the
    // button could only ever enter it.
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
  }, []);

  const goLive = useCallback(() => {
    if (!sessionRef.current) return;
    const video = videoRef.current;
    if (video) {
      resumeOnReconnectRef.current = {
        play: true,
        muted: video.muted,
        volume: video.volume,
      };
    }
    runtimeReconnectsRef.current = 0;
    lastCatchUpReconnectAtRef.current = Date.now();
    setIsBehindLive(false);
    setRetryToken(token => token + 1);
  }, []);

  const toggleLatency = useCallback(() => {
    setLatencyEnabled(current => {
      const next = !current;
      setLocalStorage(LATENCY_STORAGE_KEY, next);
      return next;
    });
  }, []);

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
  // Same PiP shortcut as the HLS player so the key does not depend on transport.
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
      const video = videoRef.current;
      if (video) setPlayerVolume(video.volume + 0.1);
    },
    { enableOnContentEditable: false },
  );
  useHotkeys(
    '9',
    () => {
      const video = videoRef.current;
      // Same as the HLS player: lowering the volume must not unmute a muted
      // stream as a side effect.
      if (!video || video.muted) return;
      setPlayerVolume(video.volume - 0.1);
    },
    { enableOnContentEditable: false },
  );

  const [controlsVisible, setControlsVisible] = useState(true);

  const handleBigUnmute = () => {
    const video = videoRef.current;
    if (!video) return;
    mutedByAutoplayRef.current = false;
    video.muted = false;
    if (video.volume === 0) video.volume = AUTOPLAY_FALLBACK_VOLUME;
    handleVolumeChange();
  };

  const showPoster = !isPlaying;

  return (
    <div
      ref={containerRef}
      className={classNames(styles.container, className)}
      id="player"
      data-protocol="webrtc"
      style={{ '--video-aspect-ratio': aspectRatio } as CSSProperties}
    >
      <div className={styles.player}>
        <video
          ref={videoRef}
          className={styles.video}
          aria-label={title}
          playsInline
          controls={false}
        />
        {showPoster && (
          <div className={styles.poster}>
            <VideoPoster online={online} initialSrc="/thumbnail.jpg" src="/thumbnail.jpg" />
          </div>
        )}

        {phase === 'connecting' && (
          <div className={styles.statusOverlay} role="status">
            <Translation
              translationKey={Localization.Frontend.Player.webrtcConnecting}
              defaultText="Connecting to the low-latency stream..."
            />
          </div>
        )}

        {phase === 'error' && (
          <div className={styles.statusOverlay} role="alert">
            <p>{errorMessage}</p>
            <button
              type="button"
              className={styles.retryButton}
              onClick={() => {
                runtimeReconnectsRef.current = 0;
                setRetryToken(token => token + 1);
              }}
            >
              {retryLabel}
            </button>
          </div>
        )}

        {bigUnmuteVisible && (
          <button
            type="button"
            className={classNames(styles.bigUnmuteButton, {
              [styles.bigUnmuteButtonLowered]: !controlsVisible,
            })}
            aria-label={unmuteLabel}
            onClick={handleBigUnmute}
          >
            <MutedFilled />
            <span>{unmuteLabel}</span>
          </button>
        )}

        <PlayerControls
          playing={isPlaying}
          muted={isMuted}
          volume={volume}
          transport={transport}
          activeTransport="webrtc"
          webrtcAvailable={webrtcAvailable}
          qualities={qualityOptions}
          selectedQuality={selectedQuality}
          activeQualityName={activeVariantName}
          latencyEnabled={latencyEnabled}
          liveEdge={!isBehindLive}
          // Hides the centre play button while the session is being negotiated; the
          // connecting overlay draws its own status text on top.
          loading={phase === 'connecting' || buffering}
          // A failed session cannot be recovered by pressing play. The error overlay carries
          // the retry action, so the centre button is not rendered at all rather than being
          // covered by the overlay.
          hideCenterPlay={phase === 'error'}
          stats={stats}
          sparklines={sparklines}
          statsOpen={statsOpen}
          fullscreen={fullscreen}
          onControlsVisibilityChange={setControlsVisible}
          callbacks={{
            onTogglePlay: togglePlayback,
            onToggleMute: toggleMute,
            onVolumeChange: setPlayerVolume,
            onGoLive: goLive,
            onTransportChange,
            onQualityChange: quality => {
              setAutoFallbackVariant(null);
              if (quality === 'auto') {
                setSelectedVariant(null);
                return;
              }
              const parsed = Number(quality);
              setSelectedVariant(Number.isFinite(parsed) ? parsed : null);
            },
            onToggleLatency: toggleLatency,
            onToggleStats: () => setStatsOpen(open => !open),
            onTogglePip: togglePip,
            onToggleFullscreen: toggleFullScreen,
          }}
        />
      </div>
    </div>
  );
};

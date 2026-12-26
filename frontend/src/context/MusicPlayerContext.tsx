import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, ReactNode } from 'react';
import Hls, { FetchLoader, HlsConfig } from 'hls.js';
import { auroraApi, auroraMusicHlsFetchSetup, isAllowedMusicHlsUrl } from '../api/aurora';

/**
 * サイト全体で 1 つの音楽プレイヤー（Docs/Music.md 10 章）。
 * <audio> と hls.js をページの外（App）に置くので、サイトの中でページを移っても曲が止まらない。
 * 曲の詳細ページ（MusicDetailPage）と画面下の再生バー（MusicMiniPlayer）が、この 1 つを操作する。
 */

/** プレイヤーで鳴らす曲。 */
export interface PlayerTrack {
  /** 曲を見分ける ID（ほかの鯖の曲は "aurora:<ノード ID>:<曲の ID>" にして、この鯖の曲とぶつからないようにする） */
  id: string;
  title: string;
  artist: string;
  /** ジャケット画像の URL（無ければ ""） */
  coverUrl: string;
  /** HLS のマスタープレイリストの URL */
  streamUrl: string;
  /** API が返した曲の長さ（秒。<audio> が長さを読めるまでの代わり。分からなければ 0） */
  durationSeconds: number;
  /** 再生バーの曲名から開く詳細ページ（無ければ /music/<id>） */
  detailPath?: string;
  /**
   * Aurora-Link でつながっている鯖の曲（Docs/AuroraLink.md）。あるときは、HLS を決まった形の URL だけ・ログインの情報を付けずに読み
   * （動画の再生ページと同じ）、ジャケット画像もプレイヤーがログインの情報を送らない口で読む（coverUrl は使わない）。
   */
  aurora?: { node: string; id: string; hasCover: boolean };
}

/** 曲の詳細ページのパス。 */
export const trackDetailPath = (track: PlayerTrack): string => track.detailPath || `/music/${encodeURIComponent(track.id)}`;

// hls.js の FetchLoader が使えるか（fetch・ReadableStream・AbortController）
const canFetch = (): boolean =>
  typeof self.fetch === 'function' &&
  typeof self.AbortController === 'function' &&
  typeof self.ReadableStream === 'function' &&
  typeof self.Request === 'function';

/**
 * ほかの鯖の曲を読む hls.js の設定（AuroraVideoPage と同じ）。この曲の HLS の決まった形の URL だけを、
 * fetch でログインの情報（Authorization ヘッダー・Cookie）を付けずに読む。HLS の使わない機能は切る。
 */
const auroraHlsConfig = (node: string, id: string): Partial<HlsConfig> => ({
  enableInterstitialPlayback: false,
  enableDateRangeMetadataCues: false,
  enableEmsgMetadataCues: false,
  enableID3MetadataCues: false,
  enableWebVTT: false,
  enableIMSC1: false,
  ...(canFetch() ? { loader: FetchLoader, fetchSetup: auroraMusicHlsFetchSetup(node, id) } : {}),
  // fetch が使えない古いブラウザーだけ XHR（同じオリジンなので Cookie は送られるが、Authorization ヘッダーは付けない）
  xhrSetup: (xhr, url) => {
    if (!isAllowedMusicHlsUrl(url, node, id)) throw new Error('blocked url');
    xhr.withCredentials = false;
  },
});

/** 音質の選択肢。level は hls.js のレベルの番号（-1 は「自動」）。 */
export interface Quality {
  level: number;
  label: string;
}

interface MusicPlayerState {
  /** 今プレイヤーに入っている曲（無ければ null） */
  track: PlayerTrack | null;
  isPlaying: boolean;
  buffering: boolean;
  currentTime: number;
  /** 曲の長さ（<audio> が読めていなければ API の値） */
  duration: number;
  volume: number;
  isMuted: boolean;
  /** 音量を JavaScript から変えられるか（iPhone・iPad の Safari は変えられない） */
  volumeSettable: boolean;
  /** hls.js で再生しているときの音質の一覧（ネイティブの HLS では空） */
  qualities: Quality[];
  selectedLevel: number;
  /** 「自動」のときに今使っている音質 */
  activeLevelLabel: string;
  playError: string;
}

interface MusicPlayerActions {
  /** 曲を入れて再生する（同じ曲ならそのまま再生を続ける）。iPhone で鳴らすため、ボタンを押した処理の中から呼ぶ */
  playTrack: (track: PlayerTrack) => void;
  /** 今の曲と同じ ID なら、曲名・ジャケットなどの表示だけを新しくする（再生は止めない） */
  updateTrack: (track: PlayerTrack) => void;
  /** 再生・一時停止を切り替える */
  togglePlayPause: () => void;
  /** 指定の位置（秒）へ移る */
  seek: (time: number) => void;
  /** 再生位置を delta 秒ずらす */
  skip: (delta: number) => void;
  setVolume: (volume: number) => void;
  toggleMute: () => void;
  /** 音質を選ぶ（-1 は自動） */
  setQuality: (level: number) => void;
  /** 止めてプレイヤーを空にする（再生バーも消える） */
  stop: () => void;
}

type MusicPlayerContextValue = MusicPlayerState & MusicPlayerActions;

const MusicPlayerContext = createContext<MusicPlayerContextValue | null>(null);

// 10 秒戻す・進める（ロック画面のボタンで秒数が来なかったとき）
const DEFAULT_SKIP_SECONDS = 10;
// 変換で作る音質（kbps）。マスタープレイリストの BANDWIDTH はこの値から少しずれることがあるので、近いものに寄せて表示する
const KNOWN_KBPS = [64, 128, 256];
const PLAY_ERROR_MESSAGE = '曲を再生できませんでした。時間をおいてもう一度お試しください。';

/** 秒を「M:SS」（1 時間以上は「H:MM:SS」）にする。数でないときは 0:00。 */
export const formatTime = (value: number): string => {
  const total = Number.isFinite(value) && value > 0 ? Math.floor(value) : 0;
  const hours = Math.floor(total / 3600);
  const minutes = Math.floor((total % 3600) / 60);
  const seconds = total % 60;
  const ss = String(seconds).padStart(2, '0');
  return hours > 0 ? `${hours}:${String(minutes).padStart(2, '0')}:${ss}` : `${minutes}:${ss}`;
};

/** hls.js のレベルの bitrate（bps）から「128k」のような表示を作る。作る音質に近ければその値に寄せる。 */
const qualityLabel = (bitrate: number): string => {
  const kbps = bitrate / 1000;
  const near = KNOWN_KBPS.find((k) => Math.abs(kbps - k) / k <= 0.3);
  return `${near ?? Math.round(kbps)}k`;
};

/** <audio> の長さ（読めていなければ fallback）。 */
const elementDuration = (el: HTMLAudioElement, fallback: number): number =>
  Number.isFinite(el.duration) && el.duration > 0 ? el.duration : fallback;

export const MusicPlayerProvider = ({ children }: { children: ReactNode }) => {
  const audioRef = useRef<HTMLAudioElement>(null);
  const hlsRef = useRef<Hls | null>(null);
  // 今の曲（イベントの処理の中で最新の値を読むため、state とは別に持つ）
  const trackRef = useRef<PlayerTrack | null>(null);

  const [track, setTrack] = useState<PlayerTrack | null>(null);
  const [isPlaying, setIsPlaying] = useState(false);
  const [buffering, setBuffering] = useState(false);
  const [currentTime, setCurrentTime] = useState(0);
  const [mediaDuration, setMediaDuration] = useState(0);
  const [volume, setVolumeState] = useState(1);
  const [isMuted, setIsMuted] = useState(false);
  const [volumeSettable, setVolumeSettable] = useState(true);
  const [qualities, setQualities] = useState<Quality[]>([]);
  const [selectedLevel, setSelectedLevel] = useState(-1);
  const [activeLevelLabel, setActiveLevelLabel] = useState('');
  const [playError, setPlayError] = useState('');

  // 音量を変えられるブラウザかを、使い捨ての <audio> で確かめる（最初に 1 回だけ）
  useEffect(() => {
    const probe = document.createElement('audio');
    probe.volume = 0.5;
    setVolumeSettable(probe.volume === 0.5);
  }, []);

  /** 今の音源を外す（hls.js を破棄し、<audio> を空にする）。 */
  const detachSource = useCallback(() => {
    const el = audioRef.current;
    if (hlsRef.current) {
      hlsRef.current.destroy();
      hlsRef.current = null;
    }
    if (el) {
      el.pause();
      el.removeAttribute('src');
      el.load();
    }
  }, []);

  /**
   * <audio> に曲のストリームをつなぐ。ボタンを押した処理の中でそのまま play() できるよう、同期でつなぐ。
   * MSE が使えるブラウザでは hls.js で再生する。ただし iPhone（iOS 17.1 以降は ManagedMediaSource だけがあり、
   * 従来の MediaSource が無い）はネイティブの HLS を使う。ManagedMediaSource は画面を消す・アプリを切り替えると
   * 読み込みを止めることがあり、ロック画面での再生（音楽の主な使い方）が途中で止まるため。
   * つなげなければ false を返す。
   */
  const attachSource = useCallback((el: HTMLAudioElement, url: string, aurora?: PlayerTrack['aurora']): boolean => {
    const nativeHls = el.canPlayType('application/vnd.apple.mpegurl') !== '';
    const hasClassicMse = typeof window !== 'undefined' && 'MediaSource' in window;
    if (Hls.isSupported() && !(nativeHls && !hasClassicMse)) {
      const hls = new Hls(aurora ? auroraHlsConfig(aurora.node, aurora.id) : undefined);
      hlsRef.current = hls;
      let networkRetries = 0;
      let mediaRecovered = false;

      // マニフェストを読んだら音質の一覧を作る
      hls.on(Hls.Events.MANIFEST_PARSED, (_event, data) => {
        if (hlsRef.current !== hls) return;
        const list = data.levels
          .map((level, index) => ({ level: index, label: qualityLabel(level.bitrate), bitrate: level.bitrate }))
          .sort((a, b) => a.bitrate - b.bitrate)
          .map(({ level, label }) => ({ level, label }));
        setQualities(list);
      });

      // 音質が切り替わったら、「自動」の横に今の音質を出す
      hls.on(Hls.Events.LEVEL_SWITCHED, (_event, data) => {
        if (hlsRef.current !== hls) return;
        const level = hls.levels[data.level];
        if (level) setActiveLevelLabel(qualityLabel(level.bitrate));
      });

      // 致命的なエラー：通信は 3 回まで読み直し（startLoad）、メディアのエラーは 1 回だけ立て直す（recoverMediaError）。
      // それでもだめなら止めて知らせる
      hls.on(Hls.Events.ERROR, (_event, data) => {
        if (!data.fatal || hlsRef.current !== hls) return;
        if (data.type === Hls.ErrorTypes.NETWORK_ERROR && networkRetries < 3) {
          networkRetries++;
          hls.startLoad();
          return;
        }
        if (data.type === Hls.ErrorTypes.MEDIA_ERROR && !mediaRecovered) {
          mediaRecovered = true;
          hls.recoverMediaError();
          return;
        }
        console.error('HLS fatal error:', data);
        setPlayError(PLAY_ERROR_MESSAGE);
        hls.destroy();
        hlsRef.current = null;
      });

      hls.loadSource(url);
      hls.attachMedia(el);
      return true;
    }

    // Safari など HLS をそのまま再生できるブラウザ（音質の選択は出ない）
    if (nativeHls) {
      el.src = url;
      return true;
    }
    return false;
  }, []);

  const playTrack = useCallback((next: PlayerTrack) => {
    const el = audioRef.current;
    if (!el) return;
    const current = trackRef.current;

    // 同じ曲：表示だけ新しくして再生を続ける（止まっていれば再生する）
    if (current && current.id === next.id && current.streamUrl === next.streamUrl && (hlsRef.current || el.getAttribute('src'))) {
      trackRef.current = next;
      setTrack(next);
      if (el.paused) el.play().catch((e) => console.error('Failed to start playback:', e));
      return;
    }

    // 別の曲：今の音源を外し、状態を空にしてからつなぐ
    detachSource();
    trackRef.current = next;
    setTrack(next);
    setPlayError('');
    setQualities([]);
    setSelectedLevel(-1);
    setActiveLevelLabel('');
    setIsPlaying(false);
    setBuffering(false);
    setCurrentTime(0);
    setMediaDuration(0);

    if (!attachSource(el, next.streamUrl, next.aurora)) {
      setPlayError('お使いのブラウザは HLS の再生に対応していません。');
      return;
    }
    el.play().catch((e) => {
      // 読み込みを止めた（別の曲に替えた）ときの AbortError は知らせない
      if (e instanceof DOMException && e.name === 'AbortError') return;
      console.error('Failed to start playback:', e);
    });
  }, [attachSource, detachSource]);

  const updateTrack = useCallback((next: PlayerTrack) => {
    const current = trackRef.current;
    if (!current || current.id !== next.id) return;
    if (current.title === next.title && current.artist === next.artist && current.coverUrl === next.coverUrl
      && current.durationSeconds === next.durationSeconds && current.detailPath === next.detailPath
      && current.aurora?.hasCover === next.aurora?.hasCover) return;
    // ストリームの URL（とほかの鯖の曲の読み方）は替えない（替えると再生が途切れる）
    const merged: PlayerTrack = {
      ...next,
      streamUrl: current.streamUrl,
      aurora: current.aurora && next.aurora ? { ...current.aurora, hasCover: next.aurora.hasCover } : current.aurora,
    };
    trackRef.current = merged;
    setTrack(merged);
  }, []);

  const togglePlayPause = useCallback(() => {
    const el = audioRef.current;
    if (!el || !trackRef.current) return;
    if (el.paused) {
      el.play().catch((e) => console.error('Failed to start playback:', e));
    } else {
      el.pause();
    }
  }, []);

  const seek = useCallback((time: number) => {
    const el = audioRef.current;
    if (!el || !trackRef.current || !Number.isFinite(time)) return;
    const end = elementDuration(el, trackRef.current.durationSeconds);
    const next = Math.max(0, end > 0 ? Math.min(time, end) : time);
    el.currentTime = next;
    setCurrentTime(next);
  }, []);

  const skip = useCallback((delta: number) => {
    const el = audioRef.current;
    if (!el) return;
    seek(el.currentTime + delta);
  }, [seek]);

  /** 音量。0 より大きくしたらミュートも解く（状態は volumechange で同期する）。 */
  const setVolume = useCallback((value: number) => {
    const el = audioRef.current;
    if (!el) return;
    el.volume = Math.min(1, Math.max(0, value));
    if (value > 0 && el.muted) el.muted = false;
  }, []);

  /** ミュートを切り替える。音量 0 のまま解くときは 0.5 に戻す（状態は volumechange で同期する）。 */
  const toggleMute = useCallback(() => {
    const el = audioRef.current;
    if (!el) return;
    if (el.muted || el.volume === 0) {
      el.muted = false;
      if (el.volume === 0) el.volume = 0.5;
    } else {
      el.muted = true;
    }
  }, []);

  /** 曲が途切れないよう、次のセグメントから切り替える（nextLevel）。 */
  const setQuality = useCallback((level: number) => {
    setSelectedLevel(level);
    if (hlsRef.current) hlsRef.current.nextLevel = level;
  }, []);

  const stop = useCallback(() => {
    detachSource();
    trackRef.current = null;
    setTrack(null);
    setPlayError('');
    setQualities([]);
    setSelectedLevel(-1);
    setActiveLevelLabel('');
    setIsPlaying(false);
    setBuffering(false);
    setCurrentTime(0);
    setMediaDuration(0);
  }, [detachSource]);

  // プロバイダーが消えるとき（ふつうはページを閉じるときだけ）に hls.js を破棄する
  useEffect(() => () => {
    if (hlsRef.current) {
      hlsRef.current.destroy();
      hlsRef.current = null;
    }
  }, []);

  // ほかの動画・音声（動画のページなど）が鳴り始めたら、こちらは一時停止する（2 つ同時に鳴らさない）
  useEffect(() => {
    const onOtherPlay = (event: Event) => {
      const el = audioRef.current;
      if (el && event.target !== el && event.target instanceof HTMLMediaElement && !el.paused) el.pause();
    };
    // play イベントは泡立たないので、捕捉の段階で受ける
    document.addEventListener('play', onOtherPlay, true);
    return () => document.removeEventListener('play', onOtherPlay, true);
  }, []);

  // --- ほかの鯖の曲のジャケット画像 ---
  // <img src> で読むと Cookie が付くので、ログインの情報を送らない口で読み、Blob の URL にする（AuroraVideoCard と同じ）。
  // 曲が入っているあいだはプレイヤーが持ち、曲が替わる・空になるときに捨てる
  const auroraNode = track?.aurora?.node;
  const auroraId = track?.aurora?.id;
  const auroraHasCover = !!track?.aurora?.hasCover;
  const auroraKey = auroraNode && auroraId ? `${auroraNode}/${auroraId}` : '';
  const [auroraCover, setAuroraCover] = useState<{ key: string; url: string } | null>(null);
  useEffect(() => {
    if (!auroraNode || !auroraId || !auroraHasCover) return;
    const ctrl = new AbortController();
    const key = `${auroraNode}/${auroraId}`;
    let objectUrl: string | null = null;
    auroraApi
      .musicCover(auroraNode, auroraId, ctrl.signal)
      .then((blob) => {
        if (ctrl.signal.aborted) return;
        objectUrl = URL.createObjectURL(blob);
        setAuroraCover({ key, url: objectUrl });
      })
      .catch(() => undefined);
    return () => {
      ctrl.abort();
      if (objectUrl) URL.revokeObjectURL(objectUrl);
      setAuroraCover((c) => (c?.key === key ? null : c));
    };
  }, [auroraNode, auroraId, auroraHasCover]);

  // 画面に渡す曲（ほかの鯖の曲は、ジャケットをプレイヤーが読んだ Blob の URL にする）
  const shownTrack = useMemo<PlayerTrack | null>(() => {
    if (!track || !track.aurora) return track;
    const url = auroraCover && auroraCover.key === auroraKey ? auroraCover.url : '';
    return track.coverUrl === url ? track : { ...track, coverUrl: url };
  }, [track, auroraCover, auroraKey]);

  // --- Media Session（ロック画面・通知の曲名とジャケット、再生ボタン）。使えるブラウザだけ ---
  const trackId = shownTrack?.id;
  const trackTitle = shownTrack?.title;
  const trackArtist = shownTrack?.artist;
  const trackCover = shownTrack?.coverUrl;
  useEffect(() => {
    if (!trackId) return;
    if (typeof navigator === 'undefined' || !('mediaSession' in navigator) || typeof MediaMetadata === 'undefined') return;
    const session = navigator.mediaSession;

    session.metadata = new MediaMetadata({
      title: trackTitle || '',
      artist: trackArtist || '',
      artwork: trackCover ? [{ src: new URL(trackCover, window.location.origin).href, type: 'image/jpeg' }] : [],
    });

    // 通知・ロック画面のボタンを <audio> の操作につなぐ（未対応の操作は例外になるので 1 つずつ試す）
    const handlers: [MediaSessionAction, MediaSessionActionHandler][] = [
      ['play', () => { audioRef.current?.play().catch(() => undefined); }],
      ['pause', () => { audioRef.current?.pause(); }],
      ['seekbackward', (d) => { skip(-(d.seekOffset || DEFAULT_SKIP_SECONDS)); }],
      ['seekforward', (d) => { skip(d.seekOffset || DEFAULT_SKIP_SECONDS); }],
      ['seekto', (d) => { if (typeof d.seekTime === 'number') seek(d.seekTime); }],
    ];
    for (const [action, handler] of handlers) {
      try {
        session.setActionHandler(action, handler);
      } catch {
        // このブラウザでは使えない操作
      }
    }

    // 曲が替わる・プレイヤーを空にするときに消す
    return () => {
      session.metadata = null;
      for (const [action] of handlers) {
        try {
          session.setActionHandler(action, null);
        } catch {
          // このブラウザでは使えない操作
        }
      }
    };
  }, [trackId, trackTitle, trackArtist, trackCover, seek, skip]);

  const duration = mediaDuration > 0 ? mediaDuration : track?.durationSeconds || 0;

  const value = useMemo<MusicPlayerContextValue>(() => ({
    track: shownTrack, isPlaying, buffering, currentTime, duration, volume, isMuted, volumeSettable,
    qualities, selectedLevel, activeLevelLabel, playError,
    playTrack, updateTrack, togglePlayPause, seek, skip, setVolume, toggleMute, setQuality, stop,
  }), [
    shownTrack, isPlaying, buffering, currentTime, duration, volume, isMuted, volumeSettable,
    qualities, selectedLevel, activeLevelLabel, playError,
    playTrack, updateTrack, togglePlayPause, seek, skip, setVolume, toggleMute, setQuality, stop,
  ]);

  return (
    <MusicPlayerContext.Provider value={value}>
      {children}
      {/* サイト全体で 1 つの <audio>。見せずに、詳細ページと再生バーの部品で操作する */}
      <audio
        ref={audioRef}
        preload="metadata"
        onPlay={() => setIsPlaying(true)}
        onPause={() => { setIsPlaying(false); setBuffering(false); }}
        onEnded={() => { setIsPlaying(false); setBuffering(false); }}
        onWaiting={() => setBuffering(true)}
        onPlaying={() => setBuffering(false)}
        onCanPlay={() => setBuffering(false)}
        onTimeUpdate={(e) => setCurrentTime(e.currentTarget.currentTime)}
        onLoadedMetadata={(e) => {
          const d = e.currentTarget.duration;
          if (Number.isFinite(d) && d > 0) setMediaDuration(d);
        }}
        onDurationChange={(e) => {
          const d = e.currentTarget.duration;
          if (Number.isFinite(d) && d > 0) setMediaDuration(d);
        }}
        onError={(e) => {
          // ネイティブの HLS で読めなかったとき（hls.js で再生しているあいだのエラーは hls.js の ERROR で扱う）。
          // MEDIA_ERR_ABORTED（1）は読み込みを止めただけ、曲が入っていないときは外しただけなので知らせない
          const mediaError = e.currentTarget.error;
          if (hlsRef.current || !trackRef.current || !mediaError || mediaError.code === 1) return;
          console.error('Audio element error:', mediaError);
          setPlayError(PLAY_ERROR_MESSAGE);
        }}
        onVolumeChange={(e) => {
          setVolumeState(e.currentTarget.volume);
          setIsMuted(e.currentTarget.muted);
        }}
      />
    </MusicPlayerContext.Provider>
  );
};

/** サイト全体の音楽プレイヤーを使う（MusicPlayerProvider の内側で）。 */
export const useMusicPlayer = (): MusicPlayerContextValue => {
  const ctx = useContext(MusicPlayerContext);
  if (!ctx) throw new Error('useMusicPlayer must be used within a MusicPlayerProvider');
  return ctx;
};

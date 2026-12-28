import { useEffect, useImperativeHandle, useRef, useState, type Ref } from "react";

/**
 * The service decodes MP3 previews to PCM/WAV to avoid Chromium MP3 decoder
 * dropouts and serves it with HTTP range support. Stream directly from the
 * scoped ticket URL and release the media transfer when the preview closes.
 */
export function MP3Preview({ url, mediaRef }: { url: string; mediaRef: Ref<HTMLAudioElement> }) {
  const [ready, setReady] = useState(false);
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  const audioRef = useRef<HTMLAudioElement | null>(null);
  useImperativeHandle(mediaRef, () => audioRef.current as HTMLAudioElement);

  useEffect(() => {
    if (error) return;
    const audio = audioRef.current;
    if (!audio) return;
    return () => {
      // Removing src and calling load() aborts an in-flight metadata/range
      // transfer when the preview closes or is retried.
      audio.pause();
      audio.removeAttribute("src");
      audio.load();
    };
  }, [url, attempt, error]);

  if (error) return <div role="alert" className="space-y-3 text-sm text-amber-200"><p>{error}</p><button type="button" className="rounded-lg border border-neutral-700 px-3 py-2 text-neutral-200" onClick={() => { setError(""); setReady(false); setAttempt(value => value + 1); }}>Retry audio preview</button></div>;
  return <>
    {!ready && <p role="status" className="text-sm text-neutral-300">Preparing audio preview…</p>}
    <audio
      key={`${url}:${attempt}`}
      ref={audioRef}
      controls
      preload="metadata"
      src={url}
      className={ready ? "w-full" : "hidden"}
      onLoadedMetadata={() => setReady(true)}
      onCanPlay={() => setReady(true)}
      onError={() => setError("Audio preview could not be loaded. Close it and try again.")}
    >This audio format cannot be played here.</audio>
  </>;
}

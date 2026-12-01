"""OpenAI-style speech endpoint in front of a local TTS model, for the GPU box.

ai-lektor's http backend POSTs {"model", "voice", "input", "response_format"}
to /v1/audio/speech and checks GET /health. Models that ship such a server
already (Higgs TTS 3 through vllm-omni) need none of this; this file is for
the ones that are only a Python package.

    TTS_ENGINE=omnivoice uv run --extra omnivoice uvicorn server:app --host 0.0.0.0 --port 8095

Voices are reference recordings in VOICES_DIR: <name>.wav plus <name>.txt with
its transcript. A request whose voice has no such pair, or names a path rather
than a file in VOICES_DIR, uses the engine's own default voice, where it has
one. Each recording is encoded once and reused for every line; editing the
pair encodes it again.

With TTS_SERVER_TOKEN set, /v1/audio/speech wants `Authorization: Bearer <it>`
(ai-lektor sends TTS_API_KEY); unset, it is open to anyone who reaches the port.

TTS_LANGUAGE (default pl) is the language chatterbox speaks; set it to ai-lektor's LANGUAGE.
"""

import hmac
import io
import logging
import os
import threading
from contextlib import asynccontextmanager
from pathlib import Path

import numpy as np
import soundfile as sf
from fastapi import FastAPI, Header, HTTPException
from fastapi.responses import Response
from pydantic import BaseModel

ENGINE = os.environ.get("TTS_ENGINE", "omnivoice").strip().lower()
VOICES_DIR = Path(os.environ.get("VOICES_DIR", Path(__file__).parent / "voices"))
TOKEN = os.environ.get("TTS_SERVER_TOKEN", "").strip()
# Chatterbox's language, ISO 639-1 like ai-lektor's LANGUAGE; OmniVoice reads the text as it comes.
LANGUAGE = os.environ.get("TTS_LANGUAGE", "pl").strip().lower()

_lock = threading.Lock()  # one GPU, one generation at a time
_model = None
# (voice, wav mtime, txt mtime) -> the engine's conditioning for that voice;
# None -> chatterbox's built-in voice.
_voices = {}
# chatterbox: low exaggeration keeps the flat, even lektor delivery.
EXAGGERATION = 0.3


class Speech(BaseModel):
    input: str
    voice: str = ""
    model: str = ""
    response_format: str = "wav"


def _voice(model, voice):
    # A file name, never a path: "../x" or "/x" would load any readable x.wav as a reference.
    if voice and Path(voice).name != voice:
        voice = ""
    wav, txt = VOICES_DIR / f"{voice}.wav", VOICES_DIR / f"{voice}.txt"
    if not (voice and wav.exists() and txt.exists()):
        return _voices.get(None)
    key = (voice, wav.stat().st_mtime_ns, txt.stat().st_mtime_ns)
    if key not in _voices:
        # An edited pair has new mtimes, so its old key is never asked for again.
        for old in [k for k in _voices if k is not None and k[0] == voice]:
            del _voices[old]
        if ENGINE == "omnivoice":
            ref_text = txt.read_text(encoding="utf-8").strip()
            _voices[key] = model.create_voice_clone_prompt(ref_audio=str(wav), ref_text=ref_text)
        else:
            model.prepare_conditionals(str(wav), exaggeration=EXAGGERATION)
            _voices[key] = model.conds
    return _voices[key]


def _load():
    global _model
    if _model is not None:
        return _model
    if ENGINE == "omnivoice":
        import torch
        from omnivoice import OmniVoice

        _model = OmniVoice.from_pretrained("k2-fsa/OmniVoice", device_map="cuda:0", dtype=torch.float16)
    elif ENGINE == "chatterbox":
        from chatterbox.mtl_tts import ChatterboxMultilingualTTS

        _model = ChatterboxMultilingualTTS.from_pretrained(device="cuda")
        _voices[None] = _model.conds
    else:
        raise RuntimeError(f"unknown TTS_ENGINE {ENGINE!r}")
    return _model


def _generate(text, voice):
    model = _load()
    conds = _voice(model, voice)
    if ENGINE == "omnivoice":
        kwargs = {"text": text}
        if conds is not None:
            kwargs["voice_clone_prompt"] = conds
        return np.asarray(model.generate(**kwargs)[0], dtype=np.float32), 24000
    # chatterbox holds one voice on the model, so set the one this line wants.
    model.conds = conds
    wav = model.generate(text, language_id=LANGUAGE, exaggeration=EXAGGERATION, cfg_weight=0.5)
    return wav.squeeze(0).cpu().numpy().astype(np.float32), model.sr


@asynccontextmanager
async def _lifespan(app):
    # Load before serving: a cold load outlasts ai-lektor's 5 s health check.
    # A failure is left to /health, which reports it and tries again.
    try:
        _load()
    except Exception:
        logging.getLogger("uvicorn.error").exception("%s model did not load", ENGINE)
    yield


app = FastAPI(lifespan=_lifespan)


@app.get("/health")
def health():
    # ai-lektor takes any 2xx as "ready", so a model that cannot load is a 503.
    if _model is None:
        try:
            with _lock:
                _load()
        except Exception as e:
            raise HTTPException(503, f"{ENGINE}: {type(e).__name__}: {e}") from e
    return {"engine": ENGINE, "loaded": True}


@app.post("/v1/audio/speech")
def speech(req: Speech, authorization: str = Header(default="")):
    if TOKEN and not hmac.compare_digest(authorization.encode(), f"Bearer {TOKEN}".encode()):
        raise HTTPException(401, "missing or wrong bearer token")
    if not req.input.strip():
        raise HTTPException(400, "empty input")
    with _lock:
        audio, rate = _generate(req.input, req.voice)
    # Speed is left to ai-lektor's atempo, which keeps the pitch; most of these
    # models have no speed control of their own.
    buf = io.BytesIO()
    sf.write(buf, audio, rate, format="WAV", subtype="PCM_16")
    return Response(buf.getvalue(), media_type="audio/wav")

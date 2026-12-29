# pi-splash-stats

Shows Splash prefill and generation statistics in Pi, and lets one Pi conversation move between Splash models served from a shared local service.

## Connection modes

**Direct Splash**:
A Pi session that talks to a detected Splash server without a **Splash Manager** in between.
_Avoid_: Unmanaged, legacy mode

**Managed Splash**:
A Pi session that `splash-man pi` started, so its requests reach Splash through the **Splash Manager**'s gateway.
_Avoid_: Proxied mode, llama-swap mode

## Splash Manager

**Splash Manager**:
The shared per-user process that owns the authenticated local gateway and the Splash backends behind it; `splash-man` is its command-line name.
_Avoid_: Companion, daemon, splash-manager, manager service

**Loaded model**:
The single model that Splash has confirmed ready with its expected identity, shared by every **Managed Splash** session.
_Avoid_: Active model, ready model, running model

**Session model**:
The model one Pi session sends prompts to; only a successful **Switch** started in that session changes it.
_Avoid_: Selected model, current model, active model

**Switch**:
Replacing the **Loaded model** with another one after in-flight work drains, ending with **Verification** of the new model.
_Avoid_: Swap, model change

**Sleep**:
The idle state in which the **Splash Manager** keeps its gateway but has stopped every Splash backend.
_Avoid_: Idle stop, suspend

**Wake**:
Leaving **Sleep** because of valid inference or a confirmed **Switch**; never caused by passive observation.
_Avoid_: Resume, auto-start

**Stop**:
The explicit end of the **Splash Manager** after in-flight work drains; nothing wakes it automatically.
_Avoid_: Shutdown, sleep, kill

**Reload**:
Replacing the **Splash Manager**'s model configuration while keeping its gateway address, without loading any model.
_Avoid_: Restart, refresh

## Verification

**Verification**:
Confirming that a running Splash backend's real model identity and usable capabilities match its configured entry.
_Avoid_: Health check, readiness check, attestation

**Model fingerprint**:
The digest of one **Verification** result, carried by chat and summary requests so their statistics refer to a known model.
_Avoid_: Model hash, attestation token

**Config generation**:
One version of the **Splash Manager**'s loaded model configuration; a **Verification** is valid only within the generation that produced it.
_Avoid_: Config version, revision

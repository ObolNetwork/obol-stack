"""Obol Stack per-caller LiteLLM keys (general_settings.custom_auth).

Loaded by LiteLLM as ``custom_auth: obol_auth.user_api_key_auth``; the
litellm pod's init container copies this file next to config.yaml in
/etc/litellm. Shipped by the base chart (ConfigMap litellm-auth in
templates/llm.yaml); this file is the only copy.

Callers:
  * LITELLM_MASTER_KEY: admin (obol CLI, serviceoffer-controller purchase
    flow, x402-verifier for sold LiteLLM offers). Handed back to LiteLLM's
    own auth, so every route works as before.
  * Client tokens: one per agent, registered as JSON files in
    OBOL_LITELLM_CLIENTS_DIR (ConfigMap llm/litellm-clients, mounted live):
        {"alias": "<name>", "token_sha256": "<hex sha256 of token>",
         "models": ["<model_name>", ...]}       # [] = every model
    Writers patch only their own key: the serviceoffer-controller
    (agent-<namespace>.json, the sub-agent's pinned model) and the obol CLI
    (hermes-<id>.json, all models).
  * Anything else: 401.

LiteLLM's own key checks do not apply here: custom_auth_run_common_checks
only filters GET /v1/models; it does not stop a token from calling another
model, paid/*, fallbacks or the model-management API. So this hook enforces,
default-deny, for client tokens:
  * the route allowlist below (no admin, management, pass-through, files,
    batches, responses ...);
  * on POST: a JSON object body, no query string (?model= beats the body in
    LiteLLM), "model" in the token's list, and none of the fields that pick
    a different model, provider, endpoint or credential.
Unknown keys get 401, refused requests from known keys 403.
"""

import hashlib
import hmac
import json
import os
import re

from fastapi import Request
from litellm.proxy._types import LitellmUserRoles, ProxyException, UserAPIKeyAuth

try:
    # LiteLLM reads the parsed body once and caches it on the request.
    # Checking that same dict means the hook and the router see one body.
    from litellm.proxy.common_utils.http_parsing_utils import _read_request_body
except ImportError:  # pragma: no cover - older/newer layouts
    _read_request_body = None

try:
    # With litellm-enterprise installed (the Obol image ships it), LiteLLM
    # wraps custom auth in enterprise_custom_auth, which accepts a returned
    # string as "authenticate with this key instead". Without it, a string
    # fails UserAPIKeyAuth validation, so the master key gets an explicit
    # admin token instead.
    from litellm_enterprise.proxy.auth.user_api_key_auth import (  # noqa: F401
        enterprise_custom_auth as _enterprise_custom_auth,
    )

    _HAND_BACK_MASTER_KEY = True
except ImportError:
    _HAND_BACK_MASTER_KEY = False

CLIENTS_DIR = os.environ.get("OBOL_LITELLM_CLIENTS_DIR", "/etc/litellm-clients")

# Routes a client token may call. Everything else is admin-only.
CLIENT_POST_ROUTES = frozenset({
    "/v1/chat/completions", "/chat/completions",
    "/v1/completions", "/completions",
    "/v1/embeddings", "/embeddings",
})
CLIENT_GET_ROUTES = frozenset({"/v1/models", "/models"})
# GET /v1/models/<id>; model ids may contain "/" (paid/<model>).
CLIENT_GET_PREFIXES = ("/v1/models/", "/models/")

# Request fields that select a different model, deployment, provider,
# endpoint or credential than the one named in "model", or fake a reply.
# LiteLLM merges request kwargs over the deployment's params, so router
# settings (fallbacks, aliases) must never be relied on to restrict a token.
FORBIDDEN_FIELDS = frozenset({
    "fallbacks", "context_window_fallbacks", "content_policy_fallbacks",
    "api_base", "base_url", "api_key", "api_version", "custom_llm_provider",
    "user_config", "model_list", "litellm_params", "deployment_id",
    "mock_response", "mock_testing_fallbacks", "mock_timeout",
})

_SHA256_HEX = re.compile(r"^[0-9a-f]{64}$")
_cache = {"stamp": None, "clients": {}}


def _load_clients():
    """Token-hash -> client, re-read whenever the directory's files change.

    A ConfigMap volume update swaps the ..data symlink to freshly written
    files, so names or mtimes change and the next request reloads.
    """
    try:
        names = sorted(
            n for n in os.listdir(CLIENTS_DIR)
            if n.endswith(".json") and not n.startswith(".")
        )
    except OSError:
        names = []
    stamp = []
    for name in names:
        try:
            stamp.append((name, os.stat(os.path.join(CLIENTS_DIR, name)).st_mtime_ns))
        except OSError:
            continue
    stamp = tuple(stamp)
    if stamp == _cache["stamp"]:
        return _cache["clients"]

    clients = {}
    for name, _ in stamp:
        try:
            with open(os.path.join(CLIENTS_DIR, name), encoding="utf-8") as f:
                entry = json.load(f)
            digest = str(entry["token_sha256"]).strip().lower()
            models = entry.get("models") or []
            if not _SHA256_HEX.match(digest) or not isinstance(models, list):
                continue
            clients[digest] = {
                "alias": str(entry.get("alias") or name[: -len(".json")]),
                "models": [str(m) for m in models],
            }
        except (OSError, ValueError, KeyError, TypeError, AttributeError):
            continue
    _cache["stamp"], _cache["clients"] = stamp, clients
    return clients


def _deny(message):
    return ProxyException(message=message, type="auth_error", param=None, code=403)


async def _request_body(request):
    if _read_request_body is not None:
        return await _read_request_body(request=request)
    raw = await request.body()
    return json.loads(raw or b"{}")


async def _check_client_request(request: Request, client: dict) -> None:
    path = request.url.path.rstrip("/") or "/"
    method = request.method.upper()

    if method == "GET":
        if path in CLIENT_GET_ROUTES or path.startswith(CLIENT_GET_PREFIXES):
            return
        raise _deny(f"GET {path} is not available to this key")
    if method != "POST" or path not in CLIENT_POST_ROUTES:
        raise _deny(f"{method} {path} is not available to this key")

    if request.url.query:
        raise _deny("query parameters are not allowed for this key")
    content_type = request.headers.get("content-type", "").split(";")[0].strip().lower()
    if content_type != "application/json":
        raise _deny("request body must be application/json")

    try:
        body = await _request_body(request)
    except Exception:
        raise _deny("request body must be JSON")
    if not isinstance(body, dict):
        raise _deny("request body must be a JSON object")

    bad = set(FORBIDDEN_FIELDS.intersection(body))
    extra = body.get("extra_body")
    if isinstance(extra, dict):
        bad |= FORBIDDEN_FIELDS.intersection(extra)
        if "model" in extra:
            bad.add("extra_body.model")
    elif extra is not None:
        bad.add("extra_body")
    if bad:
        raise _deny(f"field(s) not allowed for this key: {', '.join(sorted(bad))}")

    model = body.get("model")
    if not isinstance(model, str) or not model:
        raise _deny("request must name a model")
    allowed = client["models"]
    if allowed and model not in allowed:
        raise _deny(f"model {model!r} is not allowed for this key")


def _master_key_auth(api_key: str):
    if _HAND_BACK_MASTER_KEY:
        return api_key
    return UserAPIKeyAuth(
        api_key="obol-litellm-master-key",
        key_alias="master",
        user_id="default_user_id",
        user_role=LitellmUserRoles.PROXY_ADMIN,
    )


async def user_api_key_auth(request: Request, api_key: str):
    if not isinstance(api_key, str) or not api_key:
        raise Exception("missing API key")

    master = os.environ.get("LITELLM_MASTER_KEY", "")
    if master and hmac.compare_digest(api_key.encode(), master.encode()):
        return _master_key_auth(api_key)

    digest = hashlib.sha256(api_key.encode()).hexdigest()
    client = _load_clients().get(digest)
    if client is None:
        raise Exception("invalid API key")

    await _check_client_request(request, client)
    return UserAPIKeyAuth(
        api_key=digest,
        key_alias=client["alias"],
        key_name=client["alias"],
        user_id=client["alias"],
        models=client["models"],
        user_role=LitellmUserRoles.INTERNAL_USER,
    )

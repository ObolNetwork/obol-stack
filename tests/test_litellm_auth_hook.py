#!/usr/bin/env python3
"""Unit tests for the LiteLLM per-caller key hook (base/files/obol_auth.py).

The hook runs inside LiteLLM; here fastapi and litellm are stubbed (stdlib
only) so the enforcement logic is checked without a proxy. The live proxy
behaviour (v1.105 fork and v1.112) was checked separately; see the commit.
"""
import asyncio
import hashlib
import importlib.util
import json
import os
import sys
import tempfile
import time
import types
import unittest
from pathlib import Path

MODULE_PATH = (
    Path(__file__).resolve().parents[1]
    / "internal" / "embed" / "infrastructure" / "base" / "files" / "obol_auth.py"
)
MASTER = "sk-obol-master"


class ProxyException(Exception):
    def __init__(self, message, type, param, code=None):
        super().__init__(message)
        self.message, self.type, self.param, self.code = message, type, param, str(code)


class UserAPIKeyAuth:
    def __init__(self, **kw):
        self.__dict__.update(kw)


def install_stubs(enterprise):
    fastapi = types.ModuleType("fastapi")
    fastapi.Request = object
    types_mod = types.ModuleType("litellm.proxy._types")
    types_mod.ProxyException = ProxyException
    types_mod.UserAPIKeyAuth = UserAPIKeyAuth
    types_mod.LitellmUserRoles = types.SimpleNamespace(PROXY_ADMIN="proxy_admin", INTERNAL_USER="internal_user")
    mods = {
        "fastapi": fastapi,
        "litellm": types.ModuleType("litellm"),
        "litellm.proxy": types.ModuleType("litellm.proxy"),
        "litellm.proxy._types": types_mod,
    }
    if enterprise:
        ent = types.ModuleType("litellm_enterprise.proxy.auth.user_api_key_auth")
        ent.enterprise_custom_auth = object()
        mods["litellm_enterprise.proxy.auth.user_api_key_auth"] = ent
        for name in ("litellm_enterprise", "litellm_enterprise.proxy", "litellm_enterprise.proxy.auth"):
            mods[name] = types.ModuleType(name)
    for name in list(sys.modules):
        if name.startswith(("litellm", "fastapi")):
            del sys.modules[name]
    sys.modules.update(mods)


def load_hook(clients_dir, enterprise=True):
    install_stubs(enterprise)
    os.environ["OBOL_LITELLM_CLIENTS_DIR"] = clients_dir
    os.environ["LITELLM_MASTER_KEY"] = MASTER
    spec = importlib.util.spec_from_file_location("obol_auth_under_test", MODULE_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class FakeURL:
    def __init__(self, path, query=""):
        self.path, self.query = path, query


class FakeRequest:
    def __init__(self, method, path, body=None, query="", content_type="application/json", raw=None):
        self.method = method
        self.url = FakeURL(path, query)
        self.headers = {"content-type": content_type} if content_type else {}
        self._raw = raw if raw is not None else (json.dumps(body).encode() if body is not None else b"")

    async def body(self):
        return self._raw


def register(clients_dir, name, token, models):
    with open(os.path.join(clients_dir, name), "w") as f:
        json.dump({"alias": name[:-5], "token_sha256": hashlib.sha256(token.encode()).hexdigest(), "models": models}, f)


def chat(model, **extra):
    return {"model": model, "messages": [{"role": "user", "content": "hi"}], **extra}


class HookTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = self.tmp.name
        register(self.dir, "agent-sub.json", "tok-sub", ["m1"])
        register(self.dir, "hermes-obol-agent.json", "tok-mom", [])
        self.hook = load_hook(self.dir)

    def tearDown(self):
        self.tmp.cleanup()

    def auth(self, key, request):
        return asyncio.run(self.hook.user_api_key_auth(request, key))

    def assertDenied(self, key, request, code="403"):
        with self.assertRaises(Exception) as ctx:
            self.auth(key, request)
        if code == "401":
            self.assertNotIsInstance(ctx.exception, ProxyException)
        else:
            self.assertIsInstance(ctx.exception, ProxyException)
            self.assertEqual(ctx.exception.code, code)

    def test_master_key_handed_back_with_enterprise(self):
        req = FakeRequest("POST", "/model/new", {"model_name": "x"})
        self.assertEqual(self.auth(MASTER, req), MASTER)

    def test_master_key_admin_token_without_enterprise(self):
        hook = load_hook(self.dir, enterprise=False)
        got = asyncio.run(hook.user_api_key_auth(FakeRequest("POST", "/model/new", {}), MASTER))
        self.assertEqual(got.user_role, "proxy_admin")
        self.assertNotEqual(got.api_key, MASTER)

    def test_unknown_and_missing_keys_are_401(self):
        self.assertDenied("nope", FakeRequest("POST", "/v1/chat/completions", chat("m1")), code="401")
        self.assertDenied("", FakeRequest("POST", "/v1/chat/completions", chat("m1")), code="401")
        self.assertDenied(None, FakeRequest("POST", "/v1/chat/completions", chat("m1")), code="401")

    def test_sub_agent_own_model(self):
        for path in ("/v1/chat/completions", "/chat/completions", "/v1/completions", "/v1/embeddings/"):
            got = self.auth("tok-sub", FakeRequest("POST", path, chat("m1", stream=True, tools=[], metadata={"a": 1})))
            self.assertEqual(got.key_alias, "agent-sub")
            self.assertEqual(got.models, ["m1"])
            self.assertEqual(got.user_role, "internal_user")

    def test_sub_agent_other_models_refused(self):
        for model in ("m2", "paid/m3", "m1,paid/m3", "", None, 7):
            self.assertDenied("tok-sub", FakeRequest("POST", "/v1/chat/completions", chat(model)))

    def test_routing_and_credential_fields_refused(self):
        for field, value in (("fallbacks", ["m2"]), ("context_window_fallbacks", ["m2"]), ("user_config", {}),
                             ("api_base", "http://x"), ("base_url", "http://x"), ("api_key", "k"),
                             ("custom_llm_provider", "openai"), ("model_list", []), ("mock_response", "x"),
                             ("extra_body", {"model": "m2"}), ("extra_body", {"fallbacks": ["m2"]}),
                             ("extra_body", "x")):
            for key in ("tok-sub", "tok-mom"):
                self.assertDenied(key, FakeRequest("POST", "/v1/chat/completions", chat("m1", **{field: value})))
        self.auth("tok-sub", FakeRequest("POST", "/v1/chat/completions", chat("m1", extra_body={"top_k": 1})))

    def test_query_string_and_non_json_refused(self):
        self.assertDenied("tok-sub", FakeRequest("POST", "/v1/chat/completions", chat("m1"), query="model=paid/x"))
        self.assertDenied("tok-sub", FakeRequest("POST", "/v1/chat/completions", content_type="application/x-www-form-urlencoded", raw=b"model=m1"))
        self.assertDenied("tok-sub", FakeRequest("POST", "/v1/chat/completions", raw=b"[1]"))
        self.assertDenied("tok-sub", FakeRequest("POST", "/v1/chat/completions", raw=b"{nope"))

    def test_admin_and_other_routes_refused(self):
        for method, path in (("POST", "/model/new"), ("POST", "/model/delete"), ("GET", "/model/info"),
                             ("POST", "/key/generate"), ("POST", "/v1/responses"), ("POST", "/v1/messages"),
                             ("GET", "/v1/chat/completions"), ("DELETE", "/v1/models/m1"),
                             ("POST", "//v1/chat/completions"), ("POST", "/openai/deployments/m1/chat/completions")):
            for key in ("tok-sub", "tok-mom"):
                self.assertDenied(key, FakeRequest(method, path, chat("m1")))

    def test_model_listing_allowed(self):
        for path in ("/v1/models", "/models", "/v1/models/paid/m3", "/models/m1"):
            self.auth("tok-sub", FakeRequest("GET", path, query="detailed=true"))

    def test_mother_any_model(self):
        for model in ("m1", "m2", "paid/m3"):
            got = self.auth("tok-mom", FakeRequest("POST", "/v1/chat/completions", chat(model)))
            self.assertEqual(got.models, [])

    def test_registrations_reload_when_files_change(self):
        req = FakeRequest("POST", "/v1/chat/completions", chat("m1"))
        self.assertDenied("tok-new", req, code="401")
        register(self.dir, "agent-new.json", "tok-new", ["m1"])
        self.assertEqual(self.auth("tok-new", req).key_alias, "agent-new")
        time.sleep(0.01)
        register(self.dir, "agent-new.json", "tok-new", ["m2"])
        self.assertDenied("tok-new", req)
        os.remove(os.path.join(self.dir, "agent-new.json"))
        self.assertDenied("tok-new", req, code="401")

    def test_configmap_volume_layout_and_bad_entries(self):
        # A ConfigMap volume: keys are symlinks into a timestamped ..data dir.
        with tempfile.TemporaryDirectory() as root:
            data = os.path.join(root, "..2026_12_03_00_00_00.1")
            os.mkdir(data)
            register(data, "agent-sub.json", "tok-sub", ["m1"])
            with open(os.path.join(data, "broken.json"), "w") as f:
                f.write("{not json")
            with open(os.path.join(data, "short.json"), "w") as f:
                json.dump({"alias": "x", "token_sha256": "abc", "models": []}, f)
            os.symlink(os.path.basename(data), os.path.join(root, "..data"))
            for name in ("agent-sub.json", "broken.json", "short.json"):
                os.symlink(os.path.join("..data", name), os.path.join(root, name))
            hook = load_hook(root)
            got = asyncio.run(hook.user_api_key_auth(FakeRequest("POST", "/v1/chat/completions", chat("m1")), "tok-sub"))
            self.assertEqual(got.key_alias, "agent-sub")
            self.assertEqual(len(hook._load_clients()), 1)

    def test_missing_clients_dir_still_serves_master(self):
        hook = load_hook(os.path.join(self.dir, "absent"))
        self.assertEqual(asyncio.run(hook.user_api_key_auth(FakeRequest("GET", "/model/info"), MASTER)), MASTER)


if __name__ == "__main__":
    unittest.main()

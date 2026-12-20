import json
import traceback
from pathlib import Path

import pytest

from lazy_observe.dsn import parse_dsn

_CORPUS = json.loads(
    (Path(__file__).resolve().parents[2] / "testdata" / "dsn" / "cases.json").read_text(
        encoding="utf-8"
    )
)
assert _CORPUS["valid"] and _CORPUS["invalid"]


@pytest.mark.parametrize("case", _CORPUS["valid"], ids=lambda c: c["name"])
def test_shared_dsn_corpus_valid(case):
    dsn = parse_dsn(case["dsn"])
    assert dsn.endpoint == case["endpoint"]
    assert dsn.project == case["project"]
    assert dsn.token == case["token"]


@pytest.mark.parametrize("case", _CORPUS["invalid"], ids=lambda c: c["name"])
def test_shared_dsn_corpus_invalid(case):
    with pytest.raises(ValueError) as exc_info:
        parse_dsn(case["dsn"])
    exc = exc_info.value
    assert exc.__cause__ is None
    assert exc.__context__ is None or exc.__suppress_context__ is True
    secret = case.get("secret")
    if secret:
        assert secret not in str(exc)
        formatted = "".join(traceback.format_exception(type(exc), exc, exc.__traceback__))
        assert secret not in formatted


@pytest.mark.parametrize(
    "dsn,secret",
    [
        ("http://lo_LEAKME\uff0fx/p/app@lo_tok", "lo_LEAKME"),
        ("http://[lo_LEAKME/p/app@lo_tok", "lo_LEAKME"),
        ("http://observe.example:lo_LEAKME/p/app@lo_tok", "lo_LEAKME"),
        ("http://observe.example:99999/p/app@lo_LEAKME", "lo_LEAKME"),
    ],
)
def test_urlsplit_and_port_errors_never_leak_secret(dsn, secret):
    with pytest.raises(ValueError, match=r"^parse DSN: invalid URL$") as exc_info:
        parse_dsn(dsn)
    exc = exc_info.value
    assert secret not in str(exc)
    assert exc.__cause__ is None
    assert exc.__context__ is None
    assert exc.__suppress_context__ is True
    formatted = "".join(traceback.format_exception(type(exc), exc, exc.__traceback__))
    assert secret not in formatted


def test_valid_dsn():
    dsn = parse_dsn("http://127.0.0.1:3100/p/myapp@token123")
    assert dsn.endpoint == "http://127.0.0.1:3100"
    assert dsn.project == "myapp"
    assert dsn.token == "token123"


def test_valid_dsn_https():
    dsn = parse_dsn("https://example.com:8443/p/slug@secr3t")
    assert dsn.endpoint == "https://example.com:8443"
    assert dsn.project == "slug"
    assert dsn.token == "secr3t"


def test_dsn_repr_hides_token():
    dsn = parse_dsn("https://example.com:8443/p/slug@lo_super_secret_token")
    rendered = repr(dsn)
    assert "lo_super_secret_token" not in rendered
    assert "https://example.com:8443" in rendered
    assert "slug" in rendered


def test_escaped_slug_and_token():
    dsn = parse_dsn("http://h/p/my%20app@tok%40en")
    assert dsn.project == "my app"
    assert dsn.token == "tok@en"


@pytest.mark.parametrize(
    "bad",
    [
        "",
        "ftp://host/p/a@b",
        "http:///p/a@b",
        "http://host/p/a@b?q=1",
        "http://host/p/a@b#frag",
        "http://user:pw@host/p/a@b",
        "http://host/x/a@b",
        "http://host/p/a@b/c",
        "http://host/p/@b",
        "http://host/p/a@",
        "http://host/p/a@b@c",
    ],
)
def test_invalid_dsn(bad):
    with pytest.raises(ValueError):
        parse_dsn(bad)

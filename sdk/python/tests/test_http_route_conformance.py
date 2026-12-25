"""Shared HTTP route contract conformance tests backed by sdk/testdata/http/route_contract.json.

Exercises Django's real URL resolver (URLconf with direct paths and parameterized
``include(...)`` mounts) through both WSGI (``django.test.Client``) and ASGI
(``django.test.AsyncClient``) pipelines, rather than faking ``resolver_match``.
"""

from __future__ import annotations

import asyncio
import json
import sys
import types
from pathlib import Path

import pytest
from django.http import JsonResponse
from django.test import AsyncClient, Client as DjangoTestClient, RequestFactory, override_settings
from django.urls import include, path
from opentelemetry.sdk.metrics import MeterProvider
from opentelemetry.sdk.metrics.export import InMemoryMetricReader
from rest_framework.exceptions import APIException
from rest_framework.test import APIRequestFactory

import lazy_observe
from lazy_observe.django import _KNOWN_HTTP_METHODS, _normalize_http_method

FIXTURE_PATH = Path(__file__).resolve().parents[2] / "testdata" / "http" / "route_contract.json"
CONTRACT = json.loads(FIXTURE_PATH.read_text(encoding="utf-8"))


def test_known_http_methods_match_fixture():
    fixture_methods = CONTRACT["known_methods"]
    assert fixture_methods
    for method in fixture_methods:
        got_method, got_span_method, got_original = _normalize_http_method(method)
        assert got_method == method
        assert got_method != "_OTHER"
        assert got_span_method == method
        assert got_original is None
    assert _KNOWN_HTTP_METHODS == frozenset(fixture_methods)
    for unknown in ("PROPFIND", "FOO123"):
        assert _normalize_http_method(unknown) == ("_OTHER", "HTTP", unknown)


class _ServerError(APIException):
    status_code = 500
    default_detail = "internal failure"


def _expected_django_route(case: dict) -> str | None:
    return case["framework_routes"]["django"]


def _expected_span_name(case: dict) -> str:
    route = _expected_django_route(case)
    method_part = "HTTP" if case["expect"]["http_method"] == "_OTHER" else case["expect"]["http_method"]
    if route is not None:
        return f"{method_part} {route}"
    return case["expect"]["span_name"]


def _build_contract_urlconf(module_name: str, is_async: bool) -> str:
    """Build and register a real Django URLconf module derived from the shared fixture."""
    if is_async:
        async def ok_view(_request, **_kwargs):
            return JsonResponse({"ok": True})
    else:
        def ok_view(_request, **_kwargs):
            return JsonResponse({"ok": True})

    direct_patterns: list[tuple[str, Any]] = []
    seen_direct: set[str] = set()
    mounted_groups: dict[str, list[str]] = {}

    for case in CONTRACT["cases"]:
        if not case["matched"]:
            continue
        mounted = case.get("mounted")
        if mounted:
            prefix = mounted["django_prefix"]
            child = mounted["django_path"]
            children = mounted_groups.setdefault(prefix, [])
            if child not in children:
                children.append(child)
        else:
            django_route = _expected_django_route(case)
            assert django_route is not None
            raw_pattern = "" if django_route == "/" else django_route
            if raw_pattern not in seen_direct:
                seen_direct.add(raw_pattern)
                direct_patterns.append(path(raw_pattern, ok_view))

    urlpatterns = list(direct_patterns)
    for prefix, children in mounted_groups.items():
        sub_patterns = [path(child, ok_view) for child in children]
        urlpatterns.append(path(prefix, include(sub_patterns)))

    mod = types.ModuleType(module_name)
    mod.urlpatterns = urlpatterns  # type: ignore[attr-defined]
    sys.modules[module_name] = mod
    return module_name


def _collect_duration_points(reader: InMemoryMetricReader) -> tuple[set[str], list[dict]]:
    data = reader.get_metrics_data()
    metric_names: set[str] = set()
    points: list[dict] = []
    if data is None:
        return metric_names, points
    for rm in data.resource_metrics:
        for sm in rm.scope_metrics:
            for metric in sm.metrics:
                metric_names.add(metric.name)
                if metric.name == CONTRACT["metrics"]["duration"]:
                    for pt in metric.data.data_points:
                        points.append({"attrs": dict(pt.attributes), "count": pt.count})
    return metric_names, points


@pytest.mark.parametrize("case", CONTRACT["metric_cases"], ids=lambda case: case["name"])
@pytest.mark.parametrize("is_async", [False, True], ids=["wsgi", "asgi"])
def test_django_shared_http_metrics(client, case, is_async):
    assert CONTRACT["version"] == 3
    reader = InMemoryMetricReader()
    client.meter_provider = MeterProvider(metric_readers=[reader])
    lazy_observe._set_active(client)

    def view(request):
        if case.get("raise"):
            raise RuntimeError("dynamic failure /orders/42")
        return JsonResponse({}, status=case["status"])

    async def async_view(request):
        return view(request)

    async def fetch():
        return await AsyncClient(raise_request_exception=False).get(
            case["path"], headers={"X-Forwarded-Proto": case["forwarded_proto"]}
        )

    urlconf = types.ModuleType("tests._metric_urls")
    urlconf.urlpatterns = [path("", async_view if is_async else view)]
    try:
        with override_settings(
            ROOT_URLCONF=urlconf,
            MIDDLEWARE=["lazy_observe.DjangoMiddleware"],
            SECURE_PROXY_SSL_HEADER=("HTTP_X_FORWARDED_PROTO", "https") if case["trust_proxy"] else None,
        ):
            if is_async:
                response = asyncio.run(fetch())
            else:
                response = DjangoTestClient(raise_request_exception=False).get(
                    case["path"], HTTP_X_FORWARDED_PROTO=case["forwarded_proto"]
                )
            assert response.status_code == case["status"]
    finally:
        lazy_observe._set_active(None)

    keys = CONTRACT["attributes"]
    active = {keys["http_method"]: "GET", keys["url_scheme"]: case["url_scheme"]}
    duration = {**active, keys["http_status_code"]: case["status"]}
    if case["path"] == "/":
        duration[keys["http_route"]] = "/"
    if case["error_type"] is not None:
        duration[keys["error_type"]] = case["error_type"]
    points = {
        metric.name: metric.data.data_points
        for resource in reader.get_metrics_data().resource_metrics
        for scope in resource.scope_metrics
        for metric in scope.metrics
    }
    (counter,) = points[CONTRACT["metrics"]["active_requests"]]
    (histogram,) = points[CONTRACT["metrics"]["duration"]]
    assert counter.attributes == active
    assert counter.value == 0
    assert histogram.attributes == duration
    assert histogram.count == 1
    (span,) = client._test_span_exporter.get_finished_spans()
    assert span.attributes[keys["url_scheme"]] == case["url_scheme"]
    assert span.attributes.get(keys["error_type"]) == case["error_type"]


def test_django_wsgi_shared_http_route_contract(client):
    reader = InMemoryMetricReader()
    client.meter_provider = MeterProvider(metric_readers=[reader])
    lazy_observe._set_active(client)

    urlconf = _build_contract_urlconf("tests._contract_urls_wsgi", is_async=False)
    route_attr = CONTRACT["attributes"]["http_route"]
    method_attr = CONTRACT["attributes"]["http_method"]
    method_orig_attr = CONTRACT["attributes"]["http_method_original"]

    try:
        with override_settings(
            ROOT_URLCONF=urlconf,
            MIDDLEWARE=["lazy_observe.DjangoMiddleware"],
        ):
            http_client = DjangoTestClient()
            for case in CONTRACT["cases"]:
                response = http_client.generic(case["method"], case["request_path"])
                assert response.status_code == (200 if case["matched"] else 404), case["name"]
    finally:
        lazy_observe._set_active(None)
        sys.modules.pop(urlconf, None)

    spans = client._test_span_exporter.get_finished_spans()
    assert len(spans) == len(CONTRACT["cases"])
    for span, case in zip(spans, CONTRACT["cases"]):
        expected_route = _expected_django_route(case)
        expected_name = _expected_span_name(case)
        attrs = dict(span.attributes)
        assert span.name == expected_name, case["name"]
        assert attrs.get(method_attr) == case["expect"]["http_method"], case["name"]
        if case["expect"]["http_method_original"] is not None:
            assert attrs.get(method_orig_attr) == case["expect"]["http_method_original"], case["name"]
        else:
            assert method_orig_attr not in attrs, case["name"]
        if case["expect"]["has_http_route"]:
            assert route_attr in attrs, case["name"]
            assert attrs[route_attr] == expected_route, case["name"]
        else:
            assert route_attr not in attrs, case["name"]
            assert case["request_path"] not in span.name, case["name"]

    metric_names, points = _collect_duration_points(reader)
    assert metric_names == set(CONTRACT["metrics"]["allowed"])

    observed: dict[tuple[str | None, bool, str | None], int] = {}
    for pt in points:
        attrs = pt["attrs"]
        assert method_orig_attr not in attrs
        key = (attrs.get(method_attr), route_attr in attrs, attrs.get(route_attr))
        observed[key] = observed.get(key, 0) + pt["count"]

    expected: dict[tuple[str | None, bool, str | None], int] = {}
    for case in CONTRACT["cases"]:
        expected_route = _expected_django_route(case)
        key = (case["expect"]["http_method"], case["expect"]["has_http_route"], expected_route)
        expected[key] = expected.get(key, 0) + 1

    assert observed == expected


def test_django_asgi_shared_http_route_contract(client):
    reader = InMemoryMetricReader()
    client.meter_provider = MeterProvider(metric_readers=[reader])
    lazy_observe._set_active(client)

    urlconf = _build_contract_urlconf("tests._contract_urls_asgi", is_async=True)
    route_attr = CONTRACT["attributes"]["http_route"]
    method_attr = CONTRACT["attributes"]["http_method"]
    method_orig_attr = CONTRACT["attributes"]["http_method_original"]

    async def run():
        async_client = AsyncClient()
        for case in CONTRACT["cases"]:
            response = await async_client.generic(case["method"], case["request_path"])
            assert response.status_code == (200 if case["matched"] else 404), case["name"]

    try:
        with override_settings(
            ROOT_URLCONF=urlconf,
            MIDDLEWARE=["lazy_observe.DjangoMiddleware"],
        ):
            asyncio.run(run())
    finally:
        lazy_observe._set_active(None)
        sys.modules.pop(urlconf, None)

    spans = client._test_span_exporter.get_finished_spans()
    assert len(spans) == len(CONTRACT["cases"])
    for span, case in zip(spans, CONTRACT["cases"]):
        attrs = dict(span.attributes)
        assert span.name == _expected_span_name(case), case["name"]
        assert attrs.get(method_attr) == case["expect"]["http_method"], case["name"]
        if case["expect"]["http_method_original"] is not None:
            assert attrs.get(method_orig_attr) == case["expect"]["http_method_original"], case["name"]
        else:
            assert method_orig_attr not in attrs, case["name"]
        if case["expect"]["has_http_route"]:
            assert attrs.get(route_attr) == _expected_django_route(case), case["name"]
        else:
            assert route_attr not in attrs, case["name"]

    metric_names, points = _collect_duration_points(reader)
    assert metric_names == set(CONTRACT["metrics"]["allowed"])
    observed: dict[tuple[str | None, bool, str | None], int] = {}
    for pt in points:
        attrs = pt["attrs"]
        assert method_orig_attr not in attrs
        key = (attrs.get(method_attr), route_attr in attrs, attrs.get(route_attr))
        observed[key] = observed.get(key, 0) + pt["count"]

    expected: dict[tuple[str | None, bool, str | None], int] = {}
    for case in CONTRACT["cases"]:
        expected_route = _expected_django_route(case)
        key = (case["expect"]["http_method"], case["expect"]["has_http_route"], expected_route)
        expected[key] = expected.get(key, 0) + 1

    assert observed == expected


def test_django_and_drf_error_tags_omit_unmatched_route_and_normalize_unknown_method(client, monkeypatch):
    route_attr = CONTRACT["attributes"]["http_route"]
    method_attr = CONTRACT["attributes"]["http_method"]
    method_orig_attr = CONTRACT["attributes"]["http_method_original"]
    captured = []
    monkeypatch.setattr(client, "capture_exception", lambda *a, **k: captured.append((a, k)))

    # Django middleware unhandled 500 on unmatched route with unknown method
    def failing_view(_request):
        raise RuntimeError("boom before route match")

    mw = client.django_middleware()(failing_view)
    resp = mw(RequestFactory().generic("FOO123", "/unmatched/500", HTTP_HOST="testserver"))
    assert resp.status_code == 500
    assert len(captured) == 1
    assert route_attr not in captured[0][1]["tags"]
    assert captured[0][1]["tags"][method_attr] == "_OTHER"
    assert method_orig_attr not in captured[0][1]["tags"]

    # DRF 5xx exception on unmatched route with unknown method
    captured.clear()
    drf_req = APIRequestFactory().generic("FOO123", "/api/unmatched/500", HTTP_HOST="testserver")
    drf_resp = client.drf_exception_handler()(_ServerError("boom"), {"request": drf_req})
    assert drf_resp.status_code == 500
    assert len(captured) == 1
    assert route_attr not in captured[0][1]["tags"]
    assert captured[0][1]["tags"][method_attr] == "_OTHER"
    assert method_orig_attr not in captured[0][1]["tags"]

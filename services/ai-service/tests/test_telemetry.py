import io
import logging
from collections.abc import Iterator

import pytest
from opentelemetry import context, trace
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.sampling import Decision, ParentBased
from opentelemetry.trace import NonRecordingSpan, SpanContext, TraceFlags

from ai_service import telemetry
from ai_service.request_context import request_id_var
from ai_service.telemetry import (
    ENV_ENDPOINT,
    ENV_SDK_DISABLED,
    ENV_TRACES_ENDPOINT,
    REQUEST_ID_ATTRIBUTE,
    DropHealthProbes,
    build_tracer_provider,
    configure_tracing,
    flush,
    install_log_redaction,
)

PARENT_TRACE_ID = 0x4BF92F3577B34DA6A3CE929D0E0E4736


def sampled_parent() -> context.Context:
    """A remote, sampled parent, as the propagator extracts it from traceparent."""
    parent = SpanContext(
        trace_id=PARENT_TRACE_ID,
        span_id=0x00F067AA0BA902B7,
        is_remote=True,
        trace_flags=TraceFlags(TraceFlags.SAMPLED),
    )
    return trace.set_span_in_context(NonRecordingSpan(parent))


@pytest.fixture
def sdk_provider() -> Iterator[list[TracerProvider]]:
    """Collects SDK providers built by a test and shuts them down afterwards."""
    built: list[TracerProvider] = []
    yield built
    for tp in built:
        tp.shutdown()


def build(env: dict[str, str], built: list[TracerProvider]) -> trace.TracerProvider:
    tp = build_tracer_provider(env)
    if isinstance(tp, TracerProvider):
        built.append(tp)
    return tp


@pytest.mark.parametrize("value", ["true", "TRUE", " True "])
def test_sdk_disabled_wins_over_endpoint(value: str) -> None:
    tp = build_tracer_provider({ENV_SDK_DISABLED: value, ENV_ENDPOINT: "http://collector:4318"})
    assert isinstance(tp, trace.NoOpTracerProvider)


def test_no_endpoint_records_nothing_but_keeps_trace_ids(
    sdk_provider: list[TracerProvider],
) -> None:
    tracer = build({}, sdk_provider).get_tracer("test")

    root = tracer.start_span("root")
    assert not root.is_recording()
    assert root.get_span_context().is_valid

    # A sampled incoming parent must not turn recording on.
    child = tracer.start_span("child", context=sampled_parent())
    assert not child.is_recording()
    assert child.get_span_context().trace_id == PARENT_TRACE_ID


@pytest.mark.parametrize("key", [ENV_ENDPOINT, ENV_TRACES_ENDPOINT])
def test_endpoint_records_and_adds_request_id(key: str, sdk_provider: list[TracerProvider]) -> None:
    tracer = build({key: "http://collector:4318"}, sdk_provider).get_tracer("test")

    token = request_id_var.set("0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a")
    try:
        span = tracer.start_span("child", context=sampled_parent())
    finally:
        request_id_var.reset(token)
    # Never ended, so nothing is exported to the unreachable collector.
    assert span.is_recording()
    assert span.get_span_context().trace_id == PARENT_TRACE_ID
    assert span.attributes is not None  # type: ignore[attr-defined]
    assert span.attributes[REQUEST_ID_ATTRIBUTE] == "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"  # type: ignore[attr-defined]


@pytest.mark.parametrize(
    ("attributes", "decision"),
    [
        ({"http.target": "/internal/health/ready"}, Decision.DROP),
        ({"url.path": "/internal/health/ready"}, Decision.DROP),
        ({"http.target": "/internal/v1/chat/generate"}, Decision.RECORD_AND_SAMPLE),
        (None, Decision.RECORD_AND_SAMPLE),
    ],
)
def test_root_sampler_drops_untraced_probes(
    attributes: dict[str, str] | None, decision: Decision
) -> None:
    result = ParentBased(root=DropHealthProbes()).should_sample(
        None, PARENT_TRACE_ID, "GET", attributes=attributes
    )
    assert result.decision == decision


def test_probe_with_sampled_parent_is_traced() -> None:
    result = ParentBased(root=DropHealthProbes()).should_sample(
        sampled_parent(),
        PARENT_TRACE_ID,
        "GET",
        attributes={"http.target": "/internal/health/ready"},
    )
    assert result.decision == Decision.RECORD_AND_SAMPLE


def test_configure_tracing_installs_one_provider(monkeypatch: pytest.MonkeyPatch) -> None:
    first = configure_tracing()
    monkeypatch.setenv(ENV_ENDPOINT, "http://collector:4318")
    assert configure_tracing() is first
    assert trace.get_tracer_provider() is first


def test_flush_accepts_any_provider(sdk_provider: list[TracerProvider]) -> None:
    flush(trace.NoOpTracerProvider())
    flush(build({}, sdk_provider))
    assert telemetry.DropHealthProbes().get_description() == "DropHealthProbes"


MARKER = "s3cr3t-token"


@pytest.fixture
def otel_log() -> Iterator[io.StringIO]:
    """OpenTelemetry's log output through the redacting handler; restores the logger."""
    otel_logger = logging.getLogger("opentelemetry")
    saved = (otel_logger.propagate, list(otel_logger.handlers))
    stream = io.StringIO()
    install_log_redaction(stream)
    yield stream
    otel_logger.propagate = saved[0]
    otel_logger.handlers[:] = saved[1]


def test_redaction_keeps_cause_and_removes_endpoint(otel_log: io.StringIO) -> None:
    exporter_log = logging.getLogger("opentelemetry.exporter.otlp.proto.http.trace_exporter")
    # Messages in the formats the pinned exporter and urllib3 produce.
    exporter_log.warning(
        "Transient error %s encountered while exporting spans batch, retrying in 1.00s.",
        f"HTTPConnectionPool(host='collector', port=4318): Max retries exceeded with "
        f"url: /{MARKER}/v1/traces (Caused by NameResolutionError(...))",
    )
    exporter_log.error(
        "Failed to export spans batch code: %s, reason: %s",
        401,
        f"401 Client Error: Unauthorized for url: https://user:pw@collector/{MARKER}?k={MARKER}",
    )
    try:
        raise ConnectionError(f"POST http://collector:4318/{MARKER}/v1/traces failed")
    except ConnectionError:
        logging.getLogger("opentelemetry.sdk._shared_internal").exception(
            "Exception while exporting Span."
        )

    out = otel_log.getvalue()
    assert MARKER not in out
    assert "user:pw" not in out
    for kept in ("Max retries exceeded", "401", "Exception while exporting", "ConnectionError"):
        assert kept in out
    # At least the three messages; the traceback's source line adds one more.
    assert out.count("[redacted-url]") >= 3


def test_failed_export_is_logged_without_endpoint(
    otel_log: io.StringIO, monkeypatch: pytest.MonkeyPatch
) -> None:
    for name in ("HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY"):
        monkeypatch.delenv(name, raising=False)
    # Nothing listens on port 1, so the export fails at once; the exporter reads these.
    monkeypatch.setenv(ENV_TRACES_ENDPOINT, f"http://127.0.0.1:1/{MARKER}/v1/traces")
    monkeypatch.setenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "1")

    tp = build_tracer_provider()
    assert isinstance(tp, TracerProvider)
    tp.get_tracer("test").start_span("lost").end()
    tp.force_flush(timeout_millis=5000)
    tp.shutdown()

    out = otel_log.getvalue()
    assert "Failed to export spans batch" in out
    assert MARKER not in out

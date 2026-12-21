import io
import logging
from collections.abc import Iterator

import pytest
from opentelemetry import context, trace
from opentelemetry.sdk.resources import SERVICE_NAME
from opentelemetry.sdk.trace import ReadableSpan, TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.sdk.trace.sampling import ALWAYS_OFF, Decision, ParentBased
from opentelemetry.trace import (
    NonRecordingSpan,
    SpanContext,
    SpanKind,
    Status,
    StatusCode,
    TraceFlags,
)

from ai_service import telemetry
from ai_service.request_context import request_id_var
from ai_service.telemetry import (
    ENV_ENDPOINT,
    ENV_SDK_DISABLED,
    ENV_SERVICE_NAME,
    ENV_TRACES_ENDPOINT,
    REQUEST_ID_ATTRIBUTE,
    DropHealthProbes,
    build_tracer_provider,
    configure_tracing,
    context_from_traceparent,
    current_traceparent,
    flush,
    install_log_redaction,
    without_exception_text,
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


# --- A traceparent stored with work for another process (LGW-76) -----------------------

TRACEPARENT = f"00-{PARENT_TRACE_ID:032x}-00f067aa0ba902b7-01"


def test_current_traceparent_is_the_current_span() -> None:
    tracer = TracerProvider().get_tracer("test")
    with tracer.start_as_current_span("upload") as span:
        value = current_traceparent()

    ids = span.get_span_context()
    assert value == f"00-{ids.trace_id:032x}-{ids.span_id:016x}-{ids.trace_flags:02x}"
    assert ids.trace_flags.sampled


def test_current_traceparent_without_a_span_is_none() -> None:
    assert current_traceparent() is None


def test_context_from_a_valid_traceparent_is_its_remote_parent() -> None:
    parent = trace.get_current_span(context_from_traceparent(TRACEPARENT)).get_span_context()

    assert (parent.trace_id, parent.span_id) == (PARENT_TRACE_ID, 0x00F067AA0BA902B7)
    assert parent.is_remote


@pytest.mark.parametrize(
    "value",
    [
        None,
        "",
        "garbage",
        "00-zz",
        "\x00\r\n",
        f"00-{'0' * 32}-00f067aa0ba902b7-01",
        f"00-{PARENT_TRACE_ID:032x}-{'0' * 16}-01",
        f"ff-{PARENT_TRACE_ID:032x}-00f067aa0ba902b7-01",
    ],
)
def test_context_from_an_unusable_traceparent_never_uses_the_current_span(
    value: str | None,
) -> None:
    tracer = TracerProvider().get_tracer("test")
    with tracer.start_as_current_span("unrelated") as current:
        span = tracer.start_span("job", context=context_from_traceparent(value))

    ids = span.get_span_context()
    assert ids.is_valid
    assert ids.trace_id != current.get_span_context().trace_id
    assert span.parent is None  # type: ignore[attr-defined]


@pytest.mark.parametrize(
    ("environ", "name"),
    [
        ({}, "ai-worker"),
        ({ENV_SERVICE_NAME: "  "}, "ai-worker"),
        ({ENV_SERVICE_NAME: "renamed"}, "renamed"),
        ({ENV_ENDPOINT: "http://collector:4318"}, "ai-worker"),
        ({ENV_ENDPOINT: "http://collector:4318", ENV_SERVICE_NAME: "renamed"}, "renamed"),
    ],
    ids=["default", "blank-name", "own-name", "exporting", "exporting-own-name"],
)
def test_service_name_of_the_provider(
    environ: dict[str, str], name: str, sdk_provider: list[TracerProvider]
) -> None:
    tp = build_tracer_provider(environ, default_service_name="ai-worker")
    assert isinstance(tp, TracerProvider)
    sdk_provider.append(tp)

    assert tp.resource.attributes[SERVICE_NAME] == name


def test_configure_tracing_passes_the_default_service_name(
    monkeypatch: pytest.MonkeyPatch, sdk_provider: list[TracerProvider]
) -> None:
    for variable in (ENV_SERVICE_NAME, ENV_SDK_DISABLED, ENV_ENDPOINT, ENV_TRACES_ENDPOINT):
        monkeypatch.delenv(variable, raising=False)
    # As in a new process; the global provider of the test process stays as it is.
    monkeypatch.setattr(telemetry, "_configured", None)
    monkeypatch.setattr(telemetry, "install_log_redaction", lambda: None)
    monkeypatch.setattr(telemetry, "set_global_textmap", lambda _: None)
    monkeypatch.setattr(trace, "set_tracer_provider", lambda _: None)

    tp = configure_tracing(default_service_name="ai-worker")

    assert isinstance(tp, TracerProvider)
    sdk_provider.append(tp)
    assert tp.resource.attributes[SERVICE_NAME] == "ai-worker"


# --- Spans of an instrumentation library (LGW-76) --------------------------------------


@pytest.fixture
def spans() -> InMemorySpanExporter:
    return InMemorySpanExporter()


@pytest.fixture
def wrapped(spans: InMemorySpanExporter) -> trace.Tracer:
    tp = TracerProvider()
    tp.add_span_processor(SimpleSpanProcessor(spans))
    return without_exception_text(tp).get_tracer("test")


def only_span(spans: InMemorySpanExporter) -> ReadableSpan:
    (span,) = spans.get_finished_spans()
    return span


@pytest.mark.parametrize(
    "status",
    [StatusCode.ERROR, Status(StatusCode.ERROR, MARKER)],
    ids=["code", "status-object"],
)
@pytest.mark.parametrize("recorded", [True, False], ids=["after-an-exception", "alone"])
def test_a_wrapped_span_names_only_the_exception_type_in_its_error_status(
    wrapped: trace.Tracer,
    spans: InMemorySpanExporter,
    status: StatusCode | Status,
    recorded: bool,
) -> None:
    span = wrapped.start_span("work")
    if recorded:
        span.record_exception(ValueError(MARKER), attributes={"detail": MARKER}, escaped=True)
    if isinstance(status, Status):
        span.set_status(status)
    else:
        span.set_status(status, MARKER)
    span.end()

    finished = only_span(spans)
    assert finished.status.status_code is StatusCode.ERROR
    assert finished.status.description == ("ValueError" if recorded else None)
    assert not finished.events
    assert MARKER not in finished.to_json()


def test_a_wrapped_span_keeps_an_ok_status(
    wrapped: trace.Tracer, spans: InMemorySpanExporter
) -> None:
    span = wrapped.start_span("work")
    span.record_exception(ValueError(MARKER))
    span.set_status(StatusCode.OK)
    span.end()

    assert only_span(spans).status.status_code is StatusCode.OK
    assert only_span(spans).status.description is None


def test_a_wrapped_span_passes_everything_else_on(
    wrapped: trace.Tracer, spans: InMemorySpanExporter
) -> None:
    linked = trace.get_current_span(sampled_parent()).get_span_context()
    span = wrapped.start_span("work", kind=SpanKind.SERVER)
    assert span.is_recording()
    # The ASGI instrumentation reads the kind, which only the SDK's span has.
    assert span.kind is SpanKind.SERVER  # type: ignore[attr-defined]
    span.set_attribute("one", 1)
    span.set_attributes({"two": 2})
    span.add_event("seen", {"three": 3})
    span.add_link(linked)
    span.update_name("renamed")
    context_of_span = span.get_span_context()
    span.end(end_time=2**62)

    finished = only_span(spans)
    assert finished.name == "renamed"
    assert finished.context == context_of_span
    assert dict(finished.attributes or {}) == {"one": 1, "two": 2}
    assert [(e.name, dict(e.attributes or {})) for e in finished.events] == [("seen", {"three": 3})]
    assert [link.context for link in finished.links] == [linked]
    assert finished.end_time == 2**62
    assert not span.is_recording()


def test_an_exception_through_a_current_wrapped_span_leaves_only_its_type(
    wrapped: trace.Tracer, spans: InMemorySpanExporter
) -> None:
    error = ValueError(MARKER)
    with (
        pytest.raises(ValueError, match=MARKER) as raised,
        wrapped.start_as_current_span("outer") as outer,
    ):
        assert trace.get_current_span() is outer
        raise error

    assert raised.value is error
    finished = only_span(spans)
    assert finished.status.description == "ValueError"
    assert not finished.events
    assert MARKER not in finished.to_json()


def test_a_current_wrapped_span_is_the_parent_and_can_outlive_its_block(
    wrapped: trace.Tracer, spans: InMemorySpanExporter
) -> None:
    with wrapped.start_as_current_span("outer", end_on_exit=False) as outer:
        wrapped.start_span("inner").end()

    assert not trace.get_current_span().get_span_context().is_valid
    assert outer.is_recording()
    outer.end()

    inner, finished = spans.get_finished_spans()
    assert inner.parent is not None
    assert finished.context is not None
    assert inner.parent.span_id == finished.context.span_id


def test_a_span_that_records_nothing_is_not_wrapped() -> None:
    # OpenTelemetry compares with INVALID_SPAN by identity.
    disabled = without_exception_text(trace.NoOpTracerProvider()).get_tracer("test")
    assert disabled.start_span("work") is trace.INVALID_SPAN

    off = without_exception_text(TracerProvider(sampler=ALWAYS_OFF)).get_tracer("test")
    with off.start_as_current_span("work", context=sampled_parent()) as span:
        assert isinstance(span, NonRecordingSpan)
        # The trace still goes on, so an outgoing traceparent keeps the caller's ID.
        assert span.get_span_context().trace_id == PARENT_TRACE_ID

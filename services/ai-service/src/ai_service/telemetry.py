"""OpenTelemetry tracing setup (ADR-011).

Three modes, chosen from the standard OpenTelemetry variables:

- ``OTEL_SDK_DISABLED=true``: a no-op provider, even with an endpoint set.
- No OTLP endpoint (the base Compose stack): an SDK provider that records nothing
  (``ALWAYS_OFF``, not parent-based, so a sampled incoming parent cannot turn recording
  on). Spans still get valid trace IDs, so outgoing ``traceparent`` headers keep the
  caller's trace ID.
- An OTLP endpoint (the observability profile): spans are recorded and exported over
  OTLP/HTTP in batches. An unreachable collector only produces logged export errors; it
  never fails start-up or a request.

The default propagator (W3C TraceContext plus baggage) is replaced by TraceContext only:
baggage could carry user data from one service to the next.
"""

import logging
import os
import re
from collections.abc import Iterator, Mapping, Sequence
from contextlib import contextmanager
from typing import Any, TextIO

from opentelemetry import trace
from opentelemetry.context import Context
from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
from opentelemetry.propagate import set_global_textmap
from opentelemetry.sdk.resources import SERVICE_NAME, Resource
from opentelemetry.sdk.trace import Span, SpanProcessor, TracerProvider
from opentelemetry.sdk.trace.export import BatchSpanProcessor
from opentelemetry.sdk.trace.sampling import (
    ALWAYS_OFF,
    ALWAYS_ON,
    ParentBased,
    Sampler,
    SamplingResult,
)
from opentelemetry.trace import Link, SpanContext, SpanKind, Status, StatusCode
from opentelemetry.trace.propagation.tracecontext import TraceContextTextMapPropagator
from opentelemetry.trace.span import TraceState
from opentelemetry.util.types import Attributes

from ai_service.request_context import current_request_id

ENV_SDK_DISABLED = "OTEL_SDK_DISABLED"
ENV_SERVICE_NAME = "OTEL_SERVICE_NAME"
ENV_ENDPOINT = "OTEL_EXPORTER_OTLP_ENDPOINT"
ENV_TRACES_ENDPOINT = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"

DEFAULT_SERVICE_NAME = "ai-service"
# The span attribute that holds the request ID, so a trace can be found from the
# request_id of an error body (ADR-011).
REQUEST_ID_ATTRIBUTE = "request_id"
HEALTH_PATH_PREFIX = "/internal/health/"

# uvicorn configures only its own loggers, so a line on ai_service.* below WARNING is not
# shown. Until ai-service has JSON logging (ADR-011 logging work), the start-up line goes
# through uvicorn's general logger, next to "Started server process". In ai-worker, which runs
# no uvicorn, that logger passes the line on to the root handler.
logger = logging.getLogger("uvicorn.error")

_configured: trace.TracerProvider | None = None

# For the traceparent in a table row. Not the global propagator: the format of the row must not
# depend on what the process has configured.
_TRACE_CONTEXT = TraceContextTextMapPropagator()

# A URL in log text, up to whitespace or a quote, and the value of a "url:" / "url="
# field: urllib3 prints "Max retries exceeded with url: /path" without the scheme.
_URL = re.compile(r"""[A-Za-z][A-Za-z0-9+.-]*://[^\s"']+""")
_URL_FIELD = re.compile(r"""\b(url[:=]\s*)[^\s"')]+""", re.IGNORECASE)


def redact_urls(text: str) -> str:
    """Replace every URL in ``text``.

    Exporter errors and retry warnings contain the request URL, and an operator-supplied
    endpoint can carry credentials or a token in its path or query. The rest of the text
    (status, cause, traceback) stays, because that is what an operator needs.
    """
    return _URL_FIELD.sub(r"\1[redacted-url]", _URL.sub("[redacted-url]", text))


class _RedactingFormatter(logging.Formatter):
    def format(self, record: logging.LogRecord) -> str:
        # Redacts the whole line, including a rendered traceback.
        return redact_urls(super().format(record))


def install_log_redaction(stream: TextIO | None = None) -> logging.Handler:
    """Route OpenTelemetry's own log records through a handler that removes URLs.

    A filter on one logger would not work: Python applies a logger's filters only to
    records created by that logger, not to those of its children, and the SDK logs from
    several (``opentelemetry.sdk._shared_internal``, ``opentelemetry.exporter.otlp...``).
    The parent ``opentelemetry`` logger gets its own stderr handler and stops propagating,
    so no unredacted copy reaches uvicorn's or the root handlers. Returns the handler.
    """
    handler = logging.StreamHandler(stream)
    handler.setFormatter(_RedactingFormatter("%(levelname)s %(name)s: %(message)s"))
    otel_logger = logging.getLogger("opentelemetry")
    otel_logger.addHandler(handler)
    otel_logger.propagate = False
    return handler


class DropHealthProbes(Sampler):
    """Root sampler: probes without an incoming ``traceparent`` are not traced.

    Compose polls ``/internal/health/ready`` every few seconds; those traces would bury
    the real ones. A probe that carries ``traceparent`` has a parent, so ``ParentBased``
    never asks this sampler about it.
    """

    def should_sample(
        self,
        parent_context: Context | None,
        trace_id: int,
        name: str,
        kind: SpanKind | None = None,
        attributes: Attributes = None,
        links: Sequence[Link] | None = None,
        trace_state: TraceState | None = None,
    ) -> SamplingResult:
        sampler = ALWAYS_OFF if _is_health_probe(attributes) else ALWAYS_ON
        return sampler.should_sample(
            parent_context, trace_id, name, kind, attributes, links, trace_state
        )

    def get_description(self) -> str:
        return "DropHealthProbes"


def _is_health_probe(attributes: Attributes) -> bool:
    if not attributes:
        return False
    # url.path with the stable HTTP semantic conventions, http.target with the old ones
    # (the instrumentation default).
    for key in ("url.path", "http.target"):
        value = attributes.get(key)
        if isinstance(value, str) and value.startswith(HEALTH_PATH_PREFIX):
            return True
    return False


class RequestIdSpanProcessor(SpanProcessor):
    """Puts ``request_id`` on every span started while a request is served or a job runs.

    The HTTP server span starts before ``RequestIdMiddleware`` knows the ID, so the
    middleware sets it on that span itself.
    """

    def on_start(self, span: Span, parent_context: Context | None = None) -> None:
        request_id = current_request_id()
        if request_id is not None:
            span.set_attribute(REQUEST_ID_ATTRIBUTE, request_id)


def current_traceparent() -> str | None:
    """The current span as a ``traceparent`` value, to store with work for another process.

    ``None`` without a valid span. ``tracestate`` is not kept (ADR-011).
    """
    carrier: dict[str, str] = {}
    _TRACE_CONTEXT.inject(carrier)
    return carrier.get("traceparent")


def context_from_traceparent(value: str | None) -> Context:
    """The context to start a span from a stored ``traceparent``.

    Never depends on the current context. A missing or invalid value gives an empty context,
    so the span starts a new trace.
    """
    carrier = {} if value is None else {"traceparent": value}
    return _TRACE_CONTEXT.extract(carrier, context=Context())


class _NoExceptionTextSpan(trace.Span):
    """Keeps the message and the stack trace of an exception off the span it wraps.

    The status description of a failed span is the type of the last recorded exception, or
    nothing without one. A given description is dropped: the instrumentations and
    ``trace.use_span`` put the message there.
    """

    def __init__(self, span: trace.Span) -> None:
        self._span = span
        self._exception_type: str | None = None

    def __getattr__(self, name: str) -> Any:  # noqa: ANN401 - passed through
        # What only the SDK's span has: the ASGI instrumentation reads ``kind``.
        return getattr(self._span, name)

    def record_exception(
        self,
        exception: BaseException,
        attributes: Attributes = None,
        timestamp: int | None = None,
        escaped: bool = False,
    ) -> None:
        self._exception_type = type(exception).__name__

    def set_status(self, status: Status | StatusCode, description: str | None = None) -> None:
        code = status.status_code if isinstance(status, Status) else status
        text = self._exception_type if code is StatusCode.ERROR else None
        self._span.set_status(Status(code, text))

    # The base class defines the methods below, so __getattr__ is not asked for them.

    def end(self, end_time: int | None = None) -> None:
        self._span.end(end_time)

    def get_span_context(self) -> SpanContext:
        return self._span.get_span_context()

    def set_attributes(self, attributes: Mapping[str, Any]) -> None:
        self._span.set_attributes(attributes)

    def set_attribute(self, key: str, value: Any) -> None:  # noqa: ANN401 - passed through
        self._span.set_attribute(key, value)

    def add_event(
        self, name: str, attributes: Attributes = None, timestamp: int | None = None
    ) -> None:
        self._span.add_event(name, attributes, timestamp)

    def add_link(self, context: SpanContext, attributes: Attributes = None) -> None:
        self._span.add_link(context, attributes)

    def update_name(self, name: str) -> None:
        self._span.update_name(name)

    def is_recording(self) -> bool:
        return self._span.is_recording()


class _NoExceptionTextTracer(trace.Tracer):
    def __init__(self, tracer: trace.Tracer) -> None:
        self._tracer = tracer

    def start_span(self, *args: Any, **kwargs: Any) -> trace.Span:  # noqa: ANN401 - passed through
        span = self._tracer.start_span(*args, **kwargs)
        # A span that records nothing cannot leak. It stays as it is, because OpenTelemetry
        # compares spans with INVALID_SPAN by identity.
        return _NoExceptionTextSpan(span) if span.is_recording() else span

    # The base class returns a private context manager type of OpenTelemetry.
    @contextmanager
    def start_as_current_span(  # type: ignore[override]
        self,
        *args: Any,  # noqa: ANN401 - passed through
        end_on_exit: bool = True,
        **kwargs: Any,  # noqa: ANN401 - passed through
    ) -> Iterator[trace.Span]:
        # Not the method of the wrapped tracer: that one would make the inner span current.
        with trace.use_span(self.start_span(*args, **kwargs), end_on_exit=end_on_exit) as span:
            yield span


class _NoExceptionTextTracerProvider(trace.TracerProvider):
    def __init__(self, provider: trace.TracerProvider) -> None:
        self._provider = provider

    def get_tracer(self, *args: Any, **kwargs: Any) -> trace.Tracer:  # noqa: ANN401 - passed through
        return _NoExceptionTextTracer(self._provider.get_tracer(*args, **kwargs))


def without_exception_text(provider: trace.TracerProvider) -> trace.TracerProvider:
    """A provider for an instrumentation library whose spans never hold an exception message.

    A message can quote a document, a title or a path, and the FastAPI and httpx
    instrumentations have no option to leave it out. A failed span still gets the status
    ``ERROR``, with only the exception's type.
    """
    return _NoExceptionTextTracerProvider(provider)


def build_tracer_provider(
    environ: Mapping[str, str] | None = None,
    *,
    default_service_name: str = DEFAULT_SERVICE_NAME,
) -> trace.TracerProvider:
    """Return the tracer provider for the environment (see the module docstring).

    ``OTEL_SERVICE_NAME`` wins over ``default_service_name``.
    """
    env = os.environ if environ is None else environ
    if env.get(ENV_SDK_DISABLED, "").strip().lower() == "true":
        logger.info("tracing disabled (%s)", ENV_SDK_DISABLED)
        return trace.NoOpTracerProvider()

    service_name = env.get(ENV_SERVICE_NAME, "").strip() or default_service_name
    resource = Resource.create({SERVICE_NAME: service_name})
    endpoint = env.get(ENV_TRACES_ENDPOINT, "").strip() or env.get(ENV_ENDPOINT, "").strip()
    if not endpoint:
        logger.info("trace export off (%s is not set)", ENV_ENDPOINT)
        return TracerProvider(sampler=ALWAYS_OFF, resource=resource)

    provider = TracerProvider(sampler=ParentBased(root=DropHealthProbes()), resource=resource)
    provider.add_span_processor(RequestIdSpanProcessor())
    # The exporter reads the OTEL_EXPORTER_OTLP_* variables itself, so the base and the
    # traces-specific endpoint keep their standard meaning.
    provider.add_span_processor(BatchSpanProcessor(OTLPSpanExporter()))
    # The endpoint itself is not logged: an operator-supplied URL can carry credentials.
    logger.info("trace export on")
    return provider


def configure_tracing(*, default_service_name: str = DEFAULT_SERVICE_NAME) -> trace.TracerProvider:
    """Install the global provider and propagator once per process and return the provider.

    OpenTelemetry refuses to replace a global provider, so later calls (another
    ``create_app`` in the same process) reuse the first one.
    """
    global _configured
    if _configured is None:
        install_log_redaction()
        set_global_textmap(TraceContextTextMapPropagator())
        _configured = build_tracer_provider(default_service_name=default_service_name)
        trace.set_tracer_provider(_configured)
    return _configured


def flush(provider: trace.TracerProvider, timeout_ms: int = 5000) -> None:
    """Export buffered spans; the SDK's exit hook shuts the provider down afterwards."""
    if isinstance(provider, TracerProvider):
        provider.force_flush(timeout_millis=timeout_ms)

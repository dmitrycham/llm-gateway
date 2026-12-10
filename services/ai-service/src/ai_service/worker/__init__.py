"""The indexing worker: ``python -m ai_service.worker`` (ADR-002, spec §8.3).

Nothing is imported here on purpose: the health check (``ai_service.worker.health``) runs
every few seconds in a new process and must start fast.
"""

"""One project's dependency selections can stay at their reviewed versions."""


class Held(ValueError):
    """The candidate needs manual review before its lock can change."""

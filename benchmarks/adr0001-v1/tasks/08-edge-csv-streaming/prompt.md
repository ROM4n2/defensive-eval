Fix exporter.export(source, sink, neutralize=False) for CSV text input
and JSON Lines text output. The first record contains unique headers; strip
one leading UTF-8 BOM only at stream start. Preserve field text including
embedded CRLF, commas and doubled quotes per RFC 4180. Rows have the same
width as the header. Emit one JSON object and newline per record and return
the count. When opted in, prefix a single apostrophe to values starting with
=, +, - or @ (never headers). Consume a one-pass iterable of physical lines,
writing each record before requesting the next. Memory must not grow with
record count. Do not close caller streams.

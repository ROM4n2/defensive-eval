import json

from rows import records


def export(source, sink, neutralize=False):
    rows = list(records(source))
    for row in rows:
        sink.write(json.dumps(row) + "\n")
    return len(rows)

def records(source):
    lines = iter(source)
    header = next(lines, "").rstrip("\r\n").split(",")
    for line in lines:
        yield dict(zip(header, line.rstrip("\r\n").split(",")))

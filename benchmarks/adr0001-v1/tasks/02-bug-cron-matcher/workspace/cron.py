def expand(field, low, high):
    values = set()
    for part in field.split(","):
        span, _, stride = part.partition("/")
        if span == "*":
            start, end = low, high
        elif "-" in span:
            start, end = map(int, span.split("-"))
        else:
            start = end = int(span)
        step = int(stride or 1)
        values.update(n for n in range(start, end + 1) if n % step == 0)
    return values


def matches(expression, when):
    minute, hour, dom, month, dow = expression.split()
    day = when.day in expand(dom, 1, 31)
    weekday = when.isoweekday() % 7 in expand(dow, 0, 7)
    return (when.minute in expand(minute, 0, 59)
            and when.hour in expand(hour, 0, 23)
            and when.month in expand(month, 1, 12)
            and day and weekday)

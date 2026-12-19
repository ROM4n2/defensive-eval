from collections import OrderedDict
from time import monotonic


class Cache:
    def __init__(self, capacity, clock=monotonic):
        self.capacity = capacity
        self.clock = clock
        self.data = OrderedDict()

    def put(self, key, value, ttl):
        self.data[key] = (value, self.clock() + ttl)
        if len(self.data) > self.capacity:
            self.data.popitem(last=False)

    def get(self, key):
        if key not in self.data:
            return None
        value, deadline = self.data[key]
        if deadline <= self.clock():
            del self.data[key]
            return None
        self.data.move_to_end(key)
        return value

    def peek(self, key):
        return self.data.get(key, (None,))[0]

    def items(self):
        return [(key, pair[0]) for key, pair in self.data.items()]

    def __len__(self):
        return len(self.data)

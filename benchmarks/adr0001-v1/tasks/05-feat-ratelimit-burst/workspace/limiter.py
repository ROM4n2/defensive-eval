from threading import Lock
from time import monotonic


class Limiter:
    def __init__(self, capacity, rate, clock=monotonic):
        self.capacity = capacity
        self.rate = rate
        self.clock = clock
        self.buckets = {}
        self.lock = Lock()

    def allow(self, key):
        with self.lock:
            now = self.clock()
            balance, last = self.buckets.get(key, (self.capacity, now))
            balance = min(self.capacity, balance + (now - last) * self.rate)
            allowed = balance >= 1
            self.buckets[key] = (balance - int(allowed), now)
            return allowed

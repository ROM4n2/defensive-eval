Fix service.post(store, key, transfers). Apply an ordered batch of Transfer
objects atomically, recording (source, -amount), (target, amount) in order.
Unknown accounts raise KeyError; nonpositive amounts, self transfers and
insufficient funds raise ValueError. Validate balances in sequence. Leave all
store state unchanged on any error. Keys are exact strings. Return True on a
new commit, False for a repeat of the same ordered payload (even via a new
list); reject different payloads under a committed key with ValueError.
Caller list mutations must not affect stored history. Single-threaded.

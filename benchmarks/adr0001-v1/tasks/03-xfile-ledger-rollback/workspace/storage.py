class Store:
    def __init__(self, balances):
        self.balances = dict(balances)
        self.entries = []
        self.requests = {}

    def apply(self, transfer):
        src, dst, amount = transfer.source, transfer.target, transfer.amount
        if src == dst or amount <= 0 or self.balances[src] < amount:
            raise ValueError("invalid transfer")
        self.balances[src] -= amount
        self.entries.append((src, -amount))
        self.balances[dst] += amount
        self.entries.append((dst, amount))

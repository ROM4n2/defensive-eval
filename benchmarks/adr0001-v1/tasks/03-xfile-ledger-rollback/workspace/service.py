def post(store, key, transfers):
    token = key.lower()
    if token in store.requests:
        return False
    store.requests[token] = transfers
    for transfer in transfers:
        store.apply(transfer)
    return True

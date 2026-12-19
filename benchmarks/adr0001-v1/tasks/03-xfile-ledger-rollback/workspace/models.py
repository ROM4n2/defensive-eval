from dataclasses import dataclass


@dataclass(frozen=True)
class Transfer:
    source: str
    target: str
    amount: int

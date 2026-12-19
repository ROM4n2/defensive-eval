from dataclasses import dataclass
from typing import Callable


@dataclass(frozen=True)
class Task:
    action: Callable
    deps: tuple[str, ...] = ()

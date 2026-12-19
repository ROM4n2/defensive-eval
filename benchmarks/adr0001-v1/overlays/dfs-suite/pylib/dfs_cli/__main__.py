"""Module entrypoint for `python -m dfs_cli`."""

import sys

from .main import main

if __name__ == "__main__":
    sys.exit(main())

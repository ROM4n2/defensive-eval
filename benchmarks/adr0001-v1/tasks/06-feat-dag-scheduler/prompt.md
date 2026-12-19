Extend scheduler.run(tasks, max_concurrency=1, fail_fast=True) for a mapping
of names to Task objects with known dependencies. Return a name-to-result
dict. Submit ready tasks in lexical order, filling free slots up to the
positive integer bound (reject zero with ValueError). Dependencies must
finish successfully before dispatch. With fail_fast, stop submitting on
observed failure and propagate the original exception. In continue-on-error
mode (fail_fast=False), omit failures and all their descendants, but finish
independent work. Before any callback runs, reject cycles with ValueError
containing a real closed cycle path formatted with " -> " (e.g.
a -> b -> c -> a); either task -> dependency or dependency -> task
orientation is accepted. Preserve the serial run(tasks) API.

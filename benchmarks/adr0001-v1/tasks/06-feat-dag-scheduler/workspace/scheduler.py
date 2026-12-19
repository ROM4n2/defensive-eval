def run(tasks):
    results = {}
    remaining = dict(tasks)
    while remaining:
        for name, task in remaining.items():
            if all(dep in results for dep in task.deps):
                results[name] = task.action()
                del remaining[name]
                break
        else:
            raise ValueError("cycle")
    return results

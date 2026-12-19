from pathlib import Path
from zipfile import ZipFile


def extract(source, root, max_bytes):
    root = Path(root).resolve()
    with ZipFile(source) as archive:
        for entry in archive.infolist():
            target = (root / entry.filename).resolve()
            if not str(target).startswith(str(root)):
                raise ValueError("outside destination")
            if entry.file_size > max_bytes:
                raise ValueError("large file")
            if entry.is_dir():
                target.mkdir(parents=True, exist_ok=True)
            else:
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(archive.read(entry))

from io import BytesIO
from zipfile import ZIP_DEFLATED, ZipFile


def bundle(*members):
    stream = BytesIO()
    with ZipFile(stream, "w", ZIP_DEFLATED) as archive:
        for name, data in members:
            archive.writestr(name, data)
    stream.seek(0)
    return stream

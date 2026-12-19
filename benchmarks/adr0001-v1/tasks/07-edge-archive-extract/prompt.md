Fix archive.extract(source, root, max_bytes) for ZIP archives with POSIX
member names and an existing trusted output directory. Validate the entire
manifest before writing. Raise ValueError on absolute paths, .. components,
backslashes, ZIP symlinks, existing symlinks along the destination (including
the leaf), duplicate normalized paths, or aggregate uncompressed bytes above
max_bytes. Normalize . and repeated separators. Permit directories and empty
files. Stream file contents in bounded chunks. Assume a stable filesystem,
ordinary ZIP metadata and no file/directory type conflicts.

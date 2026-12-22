import Foundation

// Pure helpers behind session deletion, kept free of the store so they
// can be exercised without a session on disk.

/// The session folder can be removed only when it is a directory that sits
/// directly inside the data directory under a single name and is not a
/// symlink: nothing else is ever deleted.
func sessionFolderIsRemovable(path: String, dataDir: String) -> Bool {
    var isDir: ObjCBool = false
    guard FileManager.default.fileExists(atPath: path, isDirectory: &isDir), isDir.boolValue else { return false }
    var info = stat()
    guard lstat(path, &info) == 0 else { return false }
    if (info.st_mode & S_IFMT) == S_IFLNK { return false }
    let name = (path as NSString).lastPathComponent
    guard !name.isEmpty, name != ".", name != ".." else { return false }
    return (path as NSString).deletingLastPathComponent == dataDir
}

/// The pids in `ps -axo pid=,command=` output whose command line carries any
/// of the needles, minus the pids the caller already knows about. This is a
/// best-effort liveness check: it finds corridor runs that name the session
/// (a resume or a probe) or carry the session folder, and it says nothing
/// about a process that hides its arguments.
func externalRunPIDs(in psOutput: String, needles: [String], excluding: Set<Int>) -> [Int] {
    var out: [Int] = []
    for line in psOutput.split(separator: "\n", omittingEmptySubsequences: true) {
        let parts = line.split(separator: " ", maxSplits: 1, omittingEmptySubsequences: true)
        guard parts.count == 2, let pid = Int(parts[0]), !excluding.contains(pid) else { continue }
        let command = String(parts[1])
        if needles.contains(where: { command.contains($0) }) { out.append(pid) }
    }
    return out
}
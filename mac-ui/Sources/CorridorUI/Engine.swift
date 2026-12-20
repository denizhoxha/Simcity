import Foundation
import CryptoKit
import SwiftUI

// Downloads the simulation engine from the project's GitHub releases and
// keeps it up to date. Everything lives under Application Support, so the
// app needs no checkout of the repository and no folder permissions.
@MainActor
final class EngineManager: ObservableObject {
    static let shared = EngineManager()

    static let supportDir: String = {
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        let d = base.appendingPathComponent("Corridor", isDirectory: true)
        for sub in ["", "engine", "data", "casts"] {
            try? FileManager.default.createDirectory(at: d.appendingPathComponent(sub), withIntermediateDirectories: true)
        }
        return d.path
    }()

    enum Phase: Equatable {
        case idle, checking, downloading(String), failed(String)
    }

    @AppStorage("engineRepo") var repo: String = "denizhoxha/Simcity"
    @AppStorage("engineAutoUpdate") var autoUpdate = true
    @Published var phase: Phase = .idle
    @Published var installedTag: String = ""
    @Published var latestTag: String = ""
    @Published var lastChecked: Date?

    private var latest: (tag: String, zip: URL, sums: URL?)?
    private var engineDir: String { EngineManager.supportDir + "/engine" }
    private var currentFile: String { engineDir + "/current.txt" }

    private init() {
        installedTag = (try? String(contentsOfFile: currentFile, encoding: .utf8))?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
    }

    /// Path of the installed engine binary, or "" when none is installed.
    var binary: String {
        guard !installedTag.isEmpty else { return "" }
        let p = engineDir + "/" + installedTag + "/corridor"
        return FileManager.default.isExecutableFile(atPath: p) ? p : ""
    }

    var updateAvailable: Bool { !latestTag.isEmpty && latestTag != installedTag }
    var busy: Bool { if case .idle = phase { return false }; if case .failed = phase { return false }; return true }

    /// Looks up the newest release that carries a macOS engine archive, and
    /// installs it when nothing is installed yet or auto-update is on.
    func refresh(installIfNeeded: Bool = true) async {
        guard !busy else { return }
        phase = .checking
        do {
            guard let url = URL(string: "https://api.github.com/repos/\(repo)/releases?per_page=15") else {
                throw CastError.message("The repository name is not valid.")
            }
            var req = URLRequest(url: url, timeoutInterval: 30)
            req.setValue("application/vnd.github+json", forHTTPHeaderField: "Accept")
            let (data, resp) = try await URLSession.shared.data(for: req)
            guard (resp as? HTTPURLResponse)?.statusCode == 200,
                  let list = try JSONSerialization.jsonObject(with: data) as? [[String: Any]] else {
                throw CastError.message("GitHub did not return the release list for \(repo).")
            }
            latest = nil
            for rel in list where (rel["draft"] as? Bool) != true && (rel["prerelease"] as? Bool) != true {
                guard let tag = rel["tag_name"] as? String, let assets = rel["assets"] as? [[String: Any]] else { continue }
                func asset(_ test: (String) -> Bool) -> URL? {
                    for a in assets {
                        if let n = a["name"] as? String, test(n), let u = a["browser_download_url"] as? String { return URL(string: u) }
                    }
                    return nil
                }
                if let zip = asset({ $0.hasPrefix("corridor-") && $0.hasSuffix("-macos.zip") }) {
                    latest = (tag, zip, asset { $0 == "SHA256SUMS.txt" })
                    break
                }
            }
            guard let latest else { throw CastError.message("No release of \(repo) carries a macOS engine archive.") }
            latestTag = latest.tag
            lastChecked = Date()
            phase = .idle
            if installIfNeeded, binary.isEmpty || (autoUpdate && updateAvailable) {
                await install()
            }
        } catch {
            phase = .failed(error.localizedDescription)
        }
    }

    /// Downloads, verifies and installs the release found by `refresh`.
    func install() async {
        guard let latest, !busy else { return }
        phase = .downloading(latest.tag)
        do {
            let (zipData, zresp) = try await URLSession.shared.data(from: latest.zip)
            guard (zresp as? HTTPURLResponse)?.statusCode == 200 else { throw CastError.message("The engine archive could not be downloaded.") }
            // Verify the archive against the published checksums.
            if let sumsURL = latest.sums {
                let (sumsData, _) = try await URLSession.shared.data(from: sumsURL)
                let sums = String(data: sumsData, encoding: .utf8) ?? ""
                let digest = SHA256.hash(data: zipData).map { String(format: "%02x", $0) }.joined()
                let name = latest.zip.lastPathComponent
                let listed = sums.split(separator: "\n").first { $0.hasSuffix(name) }?.split(separator: " ").first.map(String.init)
                guard listed == digest else { throw CastError.message("The engine archive does not match its published checksum; it was not installed.") }
            }
            let fm = FileManager.default
            let dest = engineDir + "/" + latest.tag
            try? fm.removeItem(atPath: dest)
            try fm.createDirectory(atPath: dest, withIntermediateDirectories: true)
            let zipPath = dest + "/engine.zip"
            try zipData.write(to: URL(fileURLWithPath: zipPath))
            try run("/usr/bin/ditto", ["-x", "-k", zipPath, dest])
            #if arch(arm64)
            let arch = "arm64"
            #else
            let arch = "amd64"
            #endif
            let built = dest + "/corridor-darwin-" + arch
            guard fm.fileExists(atPath: built) else { throw CastError.message("The archive has no engine for this Mac (\(arch)).") }
            try? fm.removeItem(atPath: dest + "/corridor")
            try fm.copyItem(atPath: built, toPath: dest + "/corridor")
            try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: dest + "/corridor")
            try? fm.removeItem(atPath: zipPath)
            await installPersonas(tag: latest.tag)
            try latest.tag.write(toFile: currentFile, atomically: true, encoding: .utf8)
            installedTag = latest.tag
            phase = .idle
        } catch {
            phase = .failed(error.localizedDescription)
        }
    }

    /// The example personas ship in the repository, not in the release
    /// archive; fetch them from the source at the same tag.
    private func installPersonas(tag: String) async {
        let fm = FileManager.default
        let target = EngineManager.supportDir + "/casts/personas-at-crisis"
        guard let url = URL(string: "https://github.com/\(repo)/archive/refs/tags/\(tag).zip"),
              let (data, resp) = try? await URLSession.shared.data(from: url),
              (resp as? HTTPURLResponse)?.statusCode == 200 else { return }
        let tmp = NSTemporaryDirectory() + "corridor-src-" + UUID().uuidString
        try? fm.createDirectory(atPath: tmp, withIntermediateDirectories: true)
        defer { try? fm.removeItem(atPath: tmp) }
        let zip = tmp + "/src.zip"
        guard (try? data.write(to: URL(fileURLWithPath: zip))) != nil,
              (try? run("/usr/bin/ditto", ["-x", "-k", zip, tmp])) != nil else { return }
        for top in (try? fm.contentsOfDirectory(atPath: tmp)) ?? [] {
            let src = tmp + "/" + top + "/personas-at-crisis"
            if fm.fileExists(atPath: src) {
                try? fm.removeItem(atPath: target)
                try? fm.copyItem(atPath: src, toPath: target)
            }
        }
    }

    private func run(_ exe: String, _ args: [String]) throws {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: exe)
        p.arguments = args
        try p.run()
        p.waitUntilExit()
        if p.terminationStatus != 0 { throw CastError.message("\(exe) failed.") }
    }
}

// Engine version and update control, shown at the bottom of the sidebar.
struct EngineBadge: View {
    @ObservedObject var engine = EngineManager.shared

    var body: some View {
        HStack(spacing: 6) {
            switch engine.phase {
            case .checking:
                ProgressView().controlSize(.mini)
                Text("Checking for engine updates…")
            case .downloading(let tag):
                ProgressView().controlSize(.mini)
                Text("Downloading engine \(tag)…")
            case .failed(let msg):
                Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange)
                Text(msg).lineLimit(2).help(msg)
            case .idle:
                Image(systemName: engine.binary.isEmpty ? "xmark.circle" : "checkmark.circle.fill")
                    .foregroundStyle(engine.binary.isEmpty ? .orange : .green)
                Text(engine.installedTag.isEmpty ? "No engine installed" : "Engine \(engine.installedTag)")
                if engine.updateAvailable {
                    Button("Update to \(engine.latestTag)") { Task { await engine.install() } }
                        .controlSize(.mini).buttonStyle(.borderedProminent)
                        .transition(.scale.combined(with: .opacity))
                }
            }
            Spacer(minLength: 0)
        }
        .font(.caption2).foregroundStyle(.secondary)
        .animation(.spring(response: 0.4, dampingFraction: 0.8), value: engine.phase)
    }
}

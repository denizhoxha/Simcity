import SwiftUI

// A persona being written in the cast builder.
struct PersonaDraft: Identifiable, Hashable {
    var id = UUID()
    var name = ""
    var role = ""
    var summary = ""
    var style = ""
    var interests = ""
    var views = ""
    var guidance = ""
}

struct CastFolder: Identifiable, Hashable {
    var id: String { path }
    let name: String
    let path: String
}

enum CastError: LocalizedError {
    case message(String)
    var errorDescription: String? { if case .message(let m) = self { return m }; return nil }
}

extension Store {
    var castsRoot: String { EngineManager.supportDir + "/casts" }

    /// The built-in personas folder plus every cast created in the app.
    func castFolders() -> [CastFolder] {
        var out = [CastFolder(name: URL(fileURLWithPath: personasDir).lastPathComponent, path: personasDir)]
        let fm = FileManager.default
        for name in ((try? fm.contentsOfDirectory(atPath: castsRoot)) ?? []).sorted()
        where !name.hasPrefix(".") && castsRoot + "/" + name != personasDir {
            var isDir: ObjCBool = false
            if fm.fileExists(atPath: castsRoot + "/" + name, isDirectory: &isDir), isDir.boolValue {
                out.append(CastFolder(name: name, path: castsRoot + "/" + name))
            }
        }
        return out
    }

    func personaNames(in dir: String) -> [String] {
        let fm = FileManager.default
        return ((try? fm.contentsOfDirectory(atPath: dir)) ?? []).filter { name in
            var isDir: ObjCBool = false
            return fm.fileExists(atPath: dir + "/" + name, isDirectory: &isDir) && isDir.boolValue && !name.hasPrefix(".")
        }.sorted()
    }

    func topic(in dir: String) -> String {
        (try? String(contentsOfFile: dir + "/TOPIC.md", encoding: .utf8))?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
    }

    static func safeName(_ s: String) -> String {
        let allowed = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: " -_."))
        let cleaned = String(s.unicodeScalars.filter { allowed.contains($0) })
        return cleaned.trimmingCharacters(in: .whitespaces)
    }

    /// Writes a cast folder: one folder per persona with the four files the
    /// engine reads, plus the topic.
    func saveCast(name: String, topic: String, personas: [PersonaDraft]) throws -> String {
        let castName = Store.safeName(name).replacingOccurrences(of: " ", with: "-").lowercased()
        guard !castName.isEmpty else { throw CastError.message("Give the cast a name.") }
        let names = personas.map { Store.safeName($0.name) }
        guard names.count >= 2 else { throw CastError.message("A cast needs at least two personas.") }
        guard !names.contains(""), Set(names).count == names.count else {
            throw CastError.message("Every persona needs a distinct name.")
        }
        let fm = FileManager.default
        let dir = castsRoot + "/" + castName
        guard !fm.fileExists(atPath: dir) else { throw CastError.message("A cast named \(castName) already exists.") }
        try fm.createDirectory(atPath: dir, withIntermediateDirectories: true)
        try (topic.trimmingCharacters(in: .whitespacesAndNewlines) + "\n").write(toFile: dir + "/TOPIC.md", atomically: true, encoding: .utf8)
        for (p, n) in zip(personas, names) {
            let pd = dir + "/" + n
            try fm.createDirectory(atPath: pd, withIntermediateDirectories: true)
            let others = names.filter { $0 != n }.joined(separator: ", ")
            let profile = """
            # Profile — \(n)
            **Role:** \(p.role)

            > Simulation persona — an invented character for a private simulation.

            ## Summary
            \(p.summary)

            ## Communication style
            \(bullets(p.style))
            """
            let interests = "# Interests — \(n)\n\n\(bullets(p.interests))\n"
            let views = "# Views — \(n)\n\n\(bullets(p.views))\n"
            let guidance = """
            # Decision guidance for \(n)

            You are \(n), \(p.role). The others in the room are \(others). Each has their own agenda.

            ## How you act
            \(p.guidance.isEmpty ? "Speak in your own voice. Keep public messages short. Use private notes and whispers to coordinate with allies before things go public." : p.guidance)

            ## Reaching a decision
            When the room must decide, say plainly which outcome you support and record it in the shared state when asked to.
            """
            try (profile + "\n").write(toFile: pd + "/profile.md", atomically: true, encoding: .utf8)
            try interests.write(toFile: pd + "/interests.md", atomically: true, encoding: .utf8)
            try views.write(toFile: pd + "/views.md", atomically: true, encoding: .utf8)
            try (guidance + "\n").write(toFile: pd + "/decision-guidance.md", atomically: true, encoding: .utf8)
        }
        return dir
    }

    private func bullets(_ text: String) -> String {
        let lines = text.split(whereSeparator: \.isNewline).map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
        if lines.isEmpty { return "- (not specified)" }
        return lines.map { $0.hasPrefix("-") ? $0 : "- " + $0 }.joined(separator: "\n")
    }

    /// Asks the configured model to draft a whole cast from a one-line premise.
    func draftCast(premise: String, count: Int) async throws -> (topic: String, personas: [PersonaDraft]) {
        guard let url = URL(string: llmURL) else { throw CastError.message("The model endpoint URL is not valid.") }
        let system = "You design casts for a multi-agent political or organisational simulation. Answer with exactly one JSON object and nothing else."
        let user = """
        Premise: \(premise)

        Invent \(count) fictional characters who would be in the room, with conflicting interests. No real people.
        JSON shape:
        {"topic": "two or three sentences: the situation and the decision the room must reach",
         "personas": [{"name": "First Last", "role": "their position", "summary": "3 sentences: who they are and what they want",
           "style": "3 short lines on how they speak, separated by newlines",
           "interests": "3 short lines, separated by newlines",
           "views": "3 short lines on the issue, separated by newlines",
           "guidance": "3 sentences: how they act in public and in private, and who they court or distrust"}]}
        Names: letters, spaces and hyphens only, all distinct.
        """
        let body: [String: Any] = [
            "model": llmModel, "temperature": 0.9, "max_tokens": 4000,
            "messages": [["role": "system", "content": system], ["role": "user", "content": user]],
        ]
        var req = URLRequest(url: url, timeoutInterval: 600)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSONSerialization.data(withJSONObject: body)
        let (data, resp) = try await URLSession.shared.data(for: req)
        guard (resp as? HTTPURLResponse)?.statusCode == 200 else {
            throw CastError.message("The model endpoint answered with an error.")
        }
        guard let root = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let choices = root["choices"] as? [[String: Any]],
              let msg = choices.first?["message"] as? [String: Any],
              let content = msg["content"] as? String,
              let lo = content.firstIndex(of: "{"), let hi = content.lastIndex(of: "}"),
              let obj = try? JSONSerialization.jsonObject(with: Data(content[lo...hi].utf8)) as? [String: Any],
              let list = obj["personas"] as? [[String: Any]], !list.isEmpty
        else { throw CastError.message("The model's answer could not be read as a cast. Try again.") }
        func s(_ d: [String: Any], _ k: String) -> String {
            if let v = d[k] as? String { return v }
            if let v = d[k] as? [String] { return v.joined(separator: "\n") }
            return ""
        }
        let personas = list.map { d in
            PersonaDraft(name: Store.safeName(s(d, "name")), role: s(d, "role"), summary: s(d, "summary"),
                         style: s(d, "style"), interests: s(d, "interests"), views: s(d, "views"), guidance: s(d, "guidance"))
        }
        return (obj["topic"] as? String ?? "", personas)
    }
}

struct CastBuilderSheet: View {
    @EnvironmentObject var store: Store
    @Binding var isPresented: Bool
    var onSaved: (String) -> Void

    @State private var castName = ""
    @State private var topic = ""
    @State private var premise = ""
    @State private var count = 5
    @State private var personas: [PersonaDraft] = [PersonaDraft(), PersonaDraft()]
    @State private var selection: UUID?
    @State private var drafting = false
    @State private var error: String?
    @State private var sparkle = false

    var body: some View {
        VStack(spacing: 0) {
            HStack {
                Image(systemName: "theatermasks.fill").font(.title2).foregroundStyle(.purple)
                    .symbolEffect(.bounce, value: sparkle)
                Text("New cast").font(.title2.weight(.semibold))
                Spacer()
            }
            .padding(14)

            // Draft with the model
            VStack(alignment: .leading, spacing: 8) {
                Text("Describe the situation and let the model draft the cast, or fill it in by hand below.")
                    .font(.caption).foregroundStyle(.secondary)
                HStack {
                    TextField("e.g. A hospital board must decide whether to close the maternity ward", text: $premise)
                        .textFieldStyle(.roundedBorder)
                    Stepper("\(count) people", value: $count, in: 2...12).fixedSize()
                    Button {
                        Task { await draft() }
                    } label: {
                        if drafting {
                            ProgressView().controlSize(.small)
                        } else {
                            Label("Draft", systemImage: "sparkles")
                        }
                    }
                    .buttonStyle(.borderedProminent).tint(.purple)
                    .disabled(drafting || premise.trimmingCharacters(in: .whitespaces).count < 8)
                }
                if drafting {
                    ShimmerBar().frame(height: 4).transition(.opacity)
                }
            }
            .padding(.horizontal, 14).padding(.bottom, 10)
            .animation(.easeInOut, value: drafting)

            Divider()
            HSplitView {
                VStack(spacing: 0) {
                    List(selection: $selection) {
                        ForEach(personas) { p in
                            HStack(spacing: 8) {
                                AvatarView(name: p.name.isEmpty ? p.id.uuidString : p.name, size: 26)
                                VStack(alignment: .leading) {
                                    Text(p.name.isEmpty ? "Unnamed" : p.name).foregroundStyle(p.name.isEmpty ? .secondary : .primary)
                                    Text(p.role).font(.caption2).foregroundStyle(.secondary).lineLimit(1)
                                }
                            }
                            .tag(p.id)
                            .transition(.move(edge: .leading).combined(with: .opacity))
                        }
                    }
                    HStack {
                        Button { withAnimation(.spring) { let p = PersonaDraft(); personas.append(p); selection = p.id } } label: { Image(systemName: "plus") }
                        Button {
                            withAnimation(.spring) { personas.removeAll { $0.id == selection }; selection = personas.first?.id }
                        } label: { Image(systemName: "minus") }
                            .disabled(selection == nil || personas.count <= 2)
                        Spacer()
                    }
                    .buttonStyle(.borderless).padding(8)
                }
                .frame(minWidth: 190, maxWidth: 240)

                Form {
                    Section("Cast") {
                        TextField("Cast name", text: $castName)
                        TextField("Topic: the situation and the decision to reach", text: $topic, axis: .vertical).lineLimit(3...5)
                    }
                    if let i = personas.firstIndex(where: { $0.id == selection }) {
                        Section("Persona") {
                            TextField("Name", text: $personas[i].name)
                            TextField("Role", text: $personas[i].role)
                            TextField("Summary", text: $personas[i].summary, axis: .vertical).lineLimit(3...5)
                            TextField("How they speak (one per line)", text: $personas[i].style, axis: .vertical).lineLimit(2...4)
                            TextField("Interests (one per line)", text: $personas[i].interests, axis: .vertical).lineLimit(2...4)
                            TextField("Views (one per line)", text: $personas[i].views, axis: .vertical).lineLimit(2...4)
                            TextField("How they act, in public and private", text: $personas[i].guidance, axis: .vertical).lineLimit(2...5)
                        }
                    } else {
                        Text("Select a persona on the left.").foregroundStyle(.secondary)
                    }
                }
                .formStyle(.grouped)
                .frame(minWidth: 420)
            }

            Divider()
            HStack {
                if let error { Label(error, systemImage: "exclamationmark.triangle.fill").foregroundStyle(.orange).font(.caption) }
                Spacer()
                Button("Cancel") { isPresented = false }.keyboardShortcut(.cancelAction)
                Button("Save cast") { save() }.keyboardShortcut(.defaultAction)
            }
            .padding(12)
        }
        .frame(width: 800, height: 600)
        .onAppear { selection = personas.first?.id }
    }

    private func draft() async {
        drafting = true; error = nil
        defer { drafting = false }
        do {
            let result = try await store.draftCast(premise: premise, count: count)
            withAnimation(.spring(response: 0.5, dampingFraction: 0.7)) {
                personas = result.personas
                topic = result.topic
                if castName.isEmpty { castName = String(premise.split(separator: " ").prefix(3).joined(separator: "-")) }
                selection = personas.first?.id
            }
            sparkle.toggle()
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func save() {
        do {
            let path = try store.saveCast(name: castName, topic: topic, personas: personas)
            onSaved(path)
            isPresented = false
        } catch {
            self.error = error.localizedDescription
        }
    }
}

// A moving highlight shown while the model is drafting.
struct ShimmerBar: View {
    @State private var phase: CGFloat = -1
    var body: some View {
        GeometryReader { geo in
            Capsule().fill(.purple.opacity(0.18))
                .overlay(
                    Capsule().fill(LinearGradient(colors: [.clear, .purple, .pink, .clear], startPoint: .leading, endPoint: .trailing))
                        .frame(width: geo.size.width * 0.35)
                        .offset(x: phase * geo.size.width * 0.7)
                )
                .clipShape(Capsule())
        }
        .onAppear { withAnimation(.easeInOut(duration: 1.1).repeatForever(autoreverses: true)) { phase = 1 } }
    }
}

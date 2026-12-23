import SwiftUI
import UniformTypeIdentifiers

struct ImportView: View {
    let client: Client
    var roots: [String] = []
    var item: FeedItem?
    @State private var choices: [String] = []
    @Environment(\.dismiss) private var dismiss
    @State private var root = ""
    @State private var path: [String] = []
    @State private var directories: [String] = []
    @State private var choosing = false
    @State private var file: Data?
    @State private var name = ""
    @State private var error: String?
    @State private var busy = false
    @State private var outcome: String?

    @State private var preparing = true
    @State private var manual = false
    @State private var editingTV = false
    @State private var missingFolder = false
    @State private var show = ""
    @State private var season = ""
    @State private var shows: [String] = []
    @State private var explanation = ""
    @State private var step = "loading folders…"

    private var sub: String {
        if editingTV { return TVFolder(show: show, season: Int(season)).path }
        return path.joined(separator: "/")
    }

    private var validFolder: Bool {
        guard editingTV else { return !missingFolder }
        let validSeason = season.isEmpty || (Int(season).map { (0...9999).contains($0) } ?? false)
        return validSeason && (shows.contains(show) || TVRouting.validNewName(show))
    }

    private var location: Binding<String> {
        Binding(get: { root }, set: { value in
            manual = true
            root = value
            path = []
            editingTV = false
            missingFolder = false
            explanation = ""
            error = nil
        })
    }

    var body: some View {
        NavigationStack {
            Form {
                if let item {
                    Section(item.feedName) { Text(item.title).font(.headline) }
                } else {
                    Section("file") {
                        Button(name.isEmpty ? "choose .torrent file" : name) { choosing = true }
                    }
                }
                Section("save to") {
                    Picker("location", selection: location) {
                        Text("rTorrent default").tag("")
                        ForEach(choices, id: \.self) { Text($0) }
                    }.disabled(preparing)
                    if preparing {
                        ProgressView(step)
                        if !choices.isEmpty {
                            Button("choose manually") { manual = true }
                        }
                    } else if editingTV {
                        tvEditor
                    } else if !root.isEmpty {
                        if !path.isEmpty {
                            Button { path.removeLast() } label: { Label(sub, systemImage: "arrow.turn.up.left") }
                        }
                        if !directories.isEmpty {
                            Menu("open subfolder") {
                                ForEach(directories, id: \.self) { dir in
                                    Button(dir) {
                                        path.append(dir)
                                        missingFolder = false
                                        explanation = ""
                                    }
                                }
                            }
                        }
                    }
                }
                if missingFolder {
                    Button("use selected location anyway") {
                        missingFolder = false
                        explanation = ""
                    }
                }
                if !explanation.isEmpty {
                    Text(explanation).font(.footnote).foregroundStyle(.secondary)
                }
                if let error { Text(error).foregroundStyle(.red) }
                Button {
                    Task { await upload() }
                } label: {
                    if busy { ProgressView() } else { Label("add and start", systemImage: "play.fill") }
                }.disabled(preparing || !validFolder || (file == nil && item == nil))
            }
            .disabled(busy)
            .interactiveDismissDisabled(busy)
            .navigationTitle(item == nil ? "add torrent" : "enqueue release")
            .task(id: manual) {
                guard !manual else { preparing = false; return }
                await prepare()
            }
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("cancel") { dismiss() }.disabled(busy) }
            }
            .task(id: [root, String(preparing), String(editingTV)] + path) {
                directories = []
                guard !preparing, !editingTV, !root.isEmpty else { return }
                do {
                    let names = try await client.directories(root, sub: sub)
                    if !Task.isCancelled { directories = names }
                } catch { if !Task.isCancelled { self.error = error.localizedDescription } }
            }
            .fileImporter(isPresented: $choosing, allowedContentTypes: [.data]) { result in
                guard case .success(let url) = result else { return }
                do {
                    guard url.pathExtension.lowercased() == "torrent" else { throw RemoteError("choose a .torrent file.") }
                    file = try readFile(url, limit: 8 << 20)
                    name = url.lastPathComponent
                    error = nil
                } catch { file = nil; name = ""; self.error = error.localizedDescription }
            }
            .alert(outcome ?? "", isPresented: Binding(get: { outcome != nil }, set: { _ in outcome = nil })) {
                Button("done") { dismiss() }
            }
        }
    }

    @ViewBuilder private var tvEditor: some View {
        TextField("show folder, e.g. the.bear", text: $show)
            .textInputAutocapitalization(.never).autocorrectionDisabled()
        HStack {
            Text("season")
            TextField("none", text: $season)
                .keyboardType(.numberPad).multilineTextAlignment(.trailing)
        }
        if validFolder {
            Label("tv/\(sub)", systemImage: "folder").font(.callout.monospaced())
        } else {
            Text("choose an existing show or use lowercase letters, digits, dots and hyphens. leave season blank for a pack.")
                .font(.footnote).foregroundStyle(.secondary)
        }
        Button("browse existing folders") { location.wrappedValue = "tv" }
    }

    private func prepare() async {
        defer { if !Task.isCancelled { preparing = false } }
        choices = roots
        guard let item else { return }
        if choices.isEmpty {
            do {
                choices = try await client.snapshot().roots
            } catch {
                if !Task.isCancelled { self.error = error.localizedDescription }
                return
            }
        }
        guard let category = item.automaticRoot(in: choices) else { return }
        root = category
        guard category == "tv" else { return }
        step = "checking torrent layout…"
        async let lookup = client.directories("tv", sub: "")
        let layout = item.category == nil ? nil : try? await client.layout(item)
        let available = try? await lookup
        guard !Task.isCancelled else { return }
        shows = available ?? []
        var prediction: ShowPrediction?
        var notes: [String] = []
        if item.showDir == nil {
            step = "identifying the show on this iPhone…"
            do {
                prediction = try await TVRouting.predict(title: item.title, layout: layout, directories: shows)
            } catch {
                notes.append((error as? RemoteError)?.message ?? "on-device AI couldn’t identify this release.")
            }
        }
        guard !Task.isCancelled else { return }
        let folder = TVRouting.resolve(title: item.title, rule: item.showDir, layout: layout,
                                       directories: shows, prediction: prediction)
        show = folder?.show ?? ""
        season = folder?.season.map(String.init) ?? ""
        editingTV = item.category != nil
        if !editingTV {
            if shows.contains(show) {
                path = [show]
                if let number = folder?.season {
                    let names = try? await client.directories("tv", sub: show)
                    guard !Task.isCancelled else { return }
                    if let existing = names?.first(where: { TVRouting.seasonNumber($0) == number }) {
                        path.append(existing)
                    } else {
                        missingFolder = true
                        notes.append("season\(number) is missing. this server only supports existing folders.")
                    }
                }
            } else {
                missingFolder = true
                if let folder { notes.append("suggested tv/\(folder.path).") }
                notes.append("no matching folder found. choose an existing folder.")
            }
        }
        if folder == nil && editingTV {
            notes.append("enter the show folder or browse for it.")
        } else if folder != nil && item.showDir != nil {
            notes.append("matched your watchlist.")
        } else if folder != nil && prediction == nil {
            notes.append("suggested from the release name.")
        } else if folder != nil {
            notes.append("identified on this iPhone.")
        }
        if layout == nil && !missingFolder { notes.append("couldn’t check the file layout. verify the season.") }
        if available == nil { notes.append("couldn’t check existing folders.") }
        explanation = notes.joined(separator: " ")
    }

    private func upload() async {
        busy = true
        defer { busy = false }
        do {
            let added: Bool
            if let item {
                added = try await client.enqueue(item, root: root, sub: sub, create: editingTV)
            } else if let file {
                added = try await client.add(file, root: root, sub: sub)
            } else { return }
            outcome = added ? "torrent added" : "already queued"
        } catch { self.error = error.localizedDescription }
    }
}

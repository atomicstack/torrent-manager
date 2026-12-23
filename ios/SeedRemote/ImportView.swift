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

    private var sub: String { path.joined(separator: "/") }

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
                    Picker("location", selection: $root) {
                        Text("rTorrent default").tag("")
                        ForEach(choices, id: \.self) { Text($0) }
                    }.onChange(of: root) { path = [] }
                    if !root.isEmpty {
                        if !path.isEmpty {
                            Button { path.removeLast() } label: { Label(sub, systemImage: "arrow.turn.up.left") }
                        }
                        if !directories.isEmpty {
                            Menu("open subfolder") {
                                ForEach(directories, id: \.self) { dir in
                                    Button(dir) { path.append(dir) }
                                }
                            }
                        }
                    }
                }
                if let error { Text(error).foregroundStyle(.red) }
                Button {
                    Task { await upload() }
                } label: {
                    if busy { ProgressView() } else { Label("add and start", systemImage: "play.fill") }
                }.disabled(file == nil && item == nil)
            }
            .disabled(busy)
            .interactiveDismissDisabled(busy)
            .navigationTitle(item == nil ? "add torrent" : "enqueue release")
            .task {
                choices = roots
                if item != nil {
                    do { choices = try await client.snapshot().roots }
                    catch { self.error = error.localizedDescription }
                }
            }
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("cancel") { dismiss() }.disabled(busy) }
            }
            .task(id: [root] + path) {
                directories = []
                guard !root.isEmpty else { return }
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

    private func upload() async {
        busy = true
        defer { busy = false }
        do {
            let added: Bool
            if let item {
                added = try await client.enqueue(item, root: root, sub: sub)
            } else if let file {
                added = try await client.add(file, root: root, sub: sub)
            } else { return }
            outcome = added ? "torrent added" : "already queued"
        } catch { self.error = error.localizedDescription }
    }
}

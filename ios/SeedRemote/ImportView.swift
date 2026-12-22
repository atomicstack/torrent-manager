import SwiftUI
import UniformTypeIdentifiers

struct ImportView: View {
    let client: Client
    let roots: [String]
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
                Section("file") {
                    Button(name.isEmpty ? "choose .torrent file" : name) { choosing = true }
                }
                Section("save to") {
                    Picker("location", selection: $root) {
                        Text("rTorrent default").tag("")
                        ForEach(roots, id: \.self) { Text($0) }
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
                    if let file { Task { await upload(file) } }
                } label: {
                    if busy { ProgressView() } else { Label("add and start", systemImage: "play.fill") }
                }.disabled(file == nil)
            }
            .disabled(busy)
            .interactiveDismissDisabled(busy)
            .navigationTitle("add torrent")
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

    private func upload(_ file: Data) async {
        busy = true
        defer { busy = false }
        do {
            let added = try await client.add(file, root: root, sub: sub)
            outcome = added ? "torrent added" : "already in rTorrent"
        } catch { self.error = error.localizedDescription }
    }
}

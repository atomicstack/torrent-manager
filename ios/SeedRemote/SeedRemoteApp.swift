import SwiftUI
import UniformTypeIdentifiers

@main
struct SeedRemoteApp: App {
    var body: some Scene {
        WindowGroup { ConnectionView().tint(.indigo) }
    }
}

struct ConnectionView: View {
    @State private var client: Client?
    @State private var error: String?
    @State private var restoring = true
    @State private var confirmForget = false

    var body: some View {
        Group {
            if restoring {
                ProgressView("opening Keychain…")
            } else if let client {
                TabView {
                    TransfersView(client: client)
                        .tabItem { Label("transfers", systemImage: "arrow.up.arrow.down") }
                    FeedsView(client: client)
                        .tabItem { Label("feeds", systemImage: "dot.radiowaves.left.and.right") }
                    NavigationStack {
                        Form {
                            Section("server") {
                                Label(client.server.absoluteString, systemImage: "lock.shield")
                                Text("TLS 1.3 · client certificate").foregroundStyle(.secondary)
                            }
                            Button("forget server", role: .destructive) { confirmForget = true }
                        }.navigationTitle("connection")
                    }.tabItem { Label("connection", systemImage: "gearshape") }
                }
            } else if let error {
                ContentUnavailableView {
                    Label("could not restore pairing", systemImage: "key")
                } description: {
                    Text(error)
                } actions: {
                    Button("retry") { restore() }
                    Button("forget server", role: .destructive) { confirmForget = true }
                }
            } else {
                PairView { client = $0 }
            }
        }
        .task { restore() }
        .confirmationDialog("remove the saved identity from this device?", isPresented: $confirmForget,
                            titleVisibility: .visible) {
            Button("forget server", role: .destructive) {
                do { try Pairing.forget(); client = nil; error = nil }
                catch { self.error = error.localizedDescription; client = nil }
            }
        }
    }

    private func restore() {
        defer { restoring = false }
        do {
            let delivery = try Pairing.takeDelivery()
            if let stored = try Pairing.load() {
                client = try Client(stored)
            } else if let delivery {
                let connection = try Client(delivery)
                try delivery.save()
                client = connection
            }
            error = nil
        }
        catch { self.error = error.localizedDescription }
    }
}

struct PairView: View {
    let connected: (Client) -> Void
    @State private var profile: Profile?
    @State private var password = ""
    @State private var choosing = false
    @State private var busy = false
    @State private var error: String?

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    VStack(alignment: .leading, spacing: 12) {
                        Image(systemName: "arrow.up.arrow.down.circle.fill")
                            .font(.system(size: 54)).foregroundStyle(.white, .indigo)
                        Text("seed remote").font(.largeTitle.bold())
                        Text("manage rTorrent and enqueue RSS releases from this device.")
                            .foregroundStyle(.secondary)
                    }.padding(.vertical).listRowBackground(Color.clear)
                }
                Section {
                    Button { choosing = true } label: {
                        Label(profile == nil ? "choose device profile" : "change profile", systemImage: "doc.badge.plus")
                    }
                    if let profile {
                        Text(profile.server).textSelection(.enabled)
                        SecureField("export password", text: $password)
                            .textInputAutocapitalization(.never).autocorrectionDisabled()
                    }
                } header: { Text("pair with seedctl") } footer: {
                    Text("pair directly from your Mac, or choose a trusted .seedctl file here.")
                }
                if let error { Text(error).foregroundStyle(.red) }
                if let profile {
                    Button { Task { await pair(profile) } } label: {
                        HStack {
                            if busy { ProgressView() }
                            Text(busy ? "connecting…" : "connect and save").bold()
                        }.frame(maxWidth: .infinity)
                    }.disabled(password.isEmpty)
                }
            }
            .disabled(busy)
            .fileImporter(isPresented: $choosing, allowedContentTypes: [.data]) { result in
                guard case .success(let url) = result else { return }
                do {
                    let data = try readFile(url, limit: 128 * 1024)
                    let selected = try JSONDecoder().decode(Profile.self, from: data)
                    _ = try selected.endpoint()
                    profile = selected
                    password = ""
                    error = nil
                } catch {
                    profile = nil
                    self.error = "choose a valid .seedctl device profile."
                }
            }
        }
    }

    private func pair(_ profile: Profile) async {
        busy = true
        defer { busy = false }
        do {
            let pairing = Pairing(profile: profile, password: password)
            let client = try Client(pairing)
            _ = try await client.snapshot()
            try pairing.save()
            password = ""
            connected(client)
        } catch { self.error = error.localizedDescription }
    }
}

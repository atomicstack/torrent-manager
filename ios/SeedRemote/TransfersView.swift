import SwiftUI

func bytes(_ value: Int64) -> String {
    value == 0 ? "0 B" : ByteCountFormatter.string(fromByteCount: value, countStyle: .file)
}

enum TransferSort: String, CaseIterable {
    case activity, name, added = "date added"

    func before(_ lhs: Transfer, _ rhs: Transfer) -> Bool {
        switch self {
        case .activity:
            if lhs.running != rhs.running { return lhs.running }
            if lhs.complete != rhs.complete { return !lhs.complete }
        case .added:
            if lhs.addedAt != rhs.addedAt { return (lhs.addedAt ?? 0) > (rhs.addedAt ?? 0) }
        case .name:
            break
        }
        let order = lhs.name.localizedStandardCompare(rhs.name)
        return order == .orderedSame ? lhs.hash < rhs.hash : order == .orderedAscending
    }
}

struct TransfersView: View {
    @AppStorage("transferSort") private var sort = TransferSort.activity
    let client: Client
    @Environment(\.scenePhase) private var phase
    @State private var snapshot: Snapshot?
    @State private var disk: DiskUsage?
    @State private var search = ""
    @State private var filter = "all"
    @State private var error: String?
    @State private var pending: String?
    @State private var importing = false
    @State private var revision = 0

    private var rows: [Transfer] { snapshot?.transfers ?? [] }
    private var visible: [Transfer] {
        rows.filter {
            (filter == "all" || filter == $0.status) &&
            (search.isEmpty || $0.name.localizedCaseInsensitiveContains(search))
        }.sorted(by: sort.before)
    }

    var body: some View {
        NavigationStack {
            List {
                if let error {
                    Section {
                        Label(error, systemImage: "exclamationmark.triangle").foregroundStyle(.orange)
                        Button("retry") { revision += 1 }
                    }
                }
                if let snapshot {
                    Section {
                        HStack {
                            metric("down", value: rows.reduce(0) { $0 + $1.down }, icon: "arrow.down", color: .indigo)
                            Divider()
                            metric("up", value: rows.reduce(0) { $0 + $1.up }, icon: "arrow.up", color: .teal)
                        }.padding(.vertical, 6)
                        if let disk, disk.isUsable() { DiskBar(usage: disk) }
                    } header: {
                        Text("\(snapshot.transfers.count) transfers · \(client.server.host ?? "")")
                            .textCase(nil)
                    }
                    Section {
                        let results = visible
                        if results.isEmpty {
                            ContentUnavailableView("no transfers", systemImage: "tray",
                                description: Text(rows.isEmpty ? "tap + to add a .torrent file." : "try another filter or search."))
                        }
                        ForEach(results) { transfer in
                            NavigationLink(value: transfer.hash) {
                                VStack(alignment: .leading) {
                                    TransferRow(item: transfer)
                                    if sort == .added, let added = transfer.addedAt {
                                        Text(Date(timeIntervalSince1970: added).formatted(date: .abbreviated, time: .shortened))
                                            .font(.caption).foregroundStyle(.secondary)
                                    }
                                }
                            }
                        }
                    } header: {
                        HStack {
                            Menu {
                                Picker("status", selection: $filter) {
                                    ForEach(["all", "downloading", "seeding", "stopped"], id: \.self) { Text($0) }
                                }
                            } label: { Label(filter, systemImage: "line.3.horizontal.decrease.circle") }
                            Spacer()
                            Menu {
                                Picker("sort by", selection: $sort) {
                                    ForEach(TransferSort.allCases, id: \.self) { Text($0.rawValue) }
                                }
                            } label: { Label(sort.rawValue, systemImage: "arrow.up.arrow.down") }
                        }.textCase(nil)
                    }
                } else if error == nil { ProgressView("loading transfers…") }
            }
            .navigationTitle("transfers")
            .navigationDestination(for: String.self) { hash in
                if let item = rows.first(where: { $0.hash == hash }) {
                    Form {
                        TransferRow(item: item)
                        LabeledContent("completed", value: "\(bytes(item.completed)) of \(bytes(item.size))")
                        if let added = item.addedAt {
                            LabeledContent("date added", value: Date(timeIntervalSince1970: added).formatted())
                        }
                        Section("directory") { Text(item.directory).textSelection(.enabled) }
                        Section("info hash") { Text(hash).font(.footnote.monospaced()).textSelection(.enabled) }
                        if let error { Text(error).foregroundStyle(.orange) }
                        Button {
                            Task { await toggle(item) }
                        } label: {
                            Label(item.running ? "stop transfer" : "start transfer",
                                  systemImage: item.running ? "stop.fill" : "play.fill")
                        }.disabled(pending != nil)
                    }.navigationTitle("transfer").navigationBarTitleDisplayMode(.inline)
                } else { ContentUnavailableView("transfer no longer listed", systemImage: "tray") }
            }
            .searchable(text: $search, prompt: "search transfers")
            .toolbar {
                Button("add torrent", systemImage: "plus") { importing = true }.disabled(snapshot == nil)
            }
            .sheet(isPresented: $importing) {
                ImportView(client: client, roots: snapshot?.roots ?? [])
            }
            .refreshable { revision += 1 }
        }
        .task(id: phase == .active ? revision : nil) {
            guard phase == .active else { return }
            await followTransfers()
        }
        .task(id: phase == .active ? revision : nil) {
            guard phase == .active else { return }
            await followDisk()
        }
    }

    // Disk usage changes slowly, so poll once a minute while the tab is
    // active. A failure (older seedctl, no reading yet) keeps the last value;
    // DiskBar hides itself once that goes stale.
    private func followDisk() async {
        while !Task.isCancelled {
            if let update = try? await client.disk(), !Task.isCancelled { disk = update }
            do { try await Task.sleep(for: .seconds(60)) } catch { return }
        }
    }

    private func followTransfers() async {
        let current = revision
        var delay = 1
        while !Task.isCancelled && revision == current {
            do {
                try await client.followTransfers { update in
                    guard !Task.isCancelled, revision == current else { return }
                    snapshot = update
                    error = nil
                    delay = 1
                }
            } catch {
                guard !Task.isCancelled, revision == current else { return }
                self.error = "live updates interrupted. reconnecting… " + error.localizedDescription
                do { try await Task.sleep(for: .seconds(delay)) } catch { return }
                delay = min(15, delay * 2)
            }
        }
    }

    private func metric(_ label: String, value: Int64, icon: String, color: Color) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            Label(label, systemImage: icon).foregroundStyle(color).font(.subheadline.bold())
            Text(bytes(value) + "/s").font(.title3.bold().monospacedDigit()).minimumScaleFactor(0.7)
        }.frame(maxWidth: .infinity, alignment: .leading)
    }

    private func toggle(_ transfer: Transfer) async {
        pending = transfer.hash
        defer { pending = nil }
        do {
            try await client.setRunning(transfer, !transfer.running)
        } catch { self.error = error.localizedDescription }
    }
}

struct TransferRow: View {
    let item: Transfer
    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(item.name).font(.headline).lineLimit(3)
            HStack {
                Text(item.status).foregroundStyle(item.running ? (item.complete ? Color.teal : .indigo) : .secondary)
                Spacer()
                Text(item.progress.formatted(.percent.precision(.fractionLength(1))))
            }.font(.subheadline.weight(.medium))
            if !item.complete { ProgressView(value: item.progress) }
            HStack {
                Text(bytes(item.size))
                Spacer()
                Label(bytes(item.down) + "/s", systemImage: "arrow.down")
                Label(bytes(item.up) + "/s", systemImage: "arrow.up")
            }.font(.caption.monospacedDigit()).foregroundStyle(.secondary)
        }.padding(.vertical, 6)
    }
}

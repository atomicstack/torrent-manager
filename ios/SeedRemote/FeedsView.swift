import SwiftUI

struct FeedsView: View {
    let client: Client
    @State private var text = ""
    @State private var filter = FeedFilter.all
    @State private var offset = 0
    @State private var page: FeedPage?
    @State private var error: String?
    @State private var revision = 0

    var body: some View {
        NavigationStack {
            List {
                Picker("show", selection: $filter) {
                    Text("all").tag(FeedFilter.all)
                    Text("available").tag(FeedFilter.available)
                    Text("queued").tag(FeedFilter.queued)
                }.pickerStyle(.segmented)
                if let error {
                    Text(error).foregroundStyle(.orange)
                    Button("retry") { Task { await refresh() } }
                } else if let page {
                    let total = page.total ?? page.items.count
                    if page.items.isEmpty {
                        ContentUnavailableView("no feed items", systemImage: "tray")
                    }
                    ForEach(page.items) { item in
                        NavigationLink {
                            Form {
                                Text(item.title).font(.headline).textSelection(.enabled)
                                LabeledContent("feed", value: item.feedName)
                                LabeledContent("first seen", value: Date(timeIntervalSince1970: item.firstSeenAt).formatted())
                                if let size = item.totalBytes { LabeledContent("size", value: bytes(size)) }
                                if let rule = item.matchedRule { LabeledContent("rule", value: rule) }
                                if let source = item.enqueueSource { LabeledContent("queued", value: source) }
                                if let dir = item.enqueueSaveDir { Section("destination") { Text(dir) } }
                                if let hash = item.infoHash { Section("info hash") { Text(hash).textSelection(.enabled) } }
                            }.navigationTitle("feed item").navigationBarTitleDisplayMode(.inline)
                        } label: {
                            VStack(alignment: .leading, spacing: 6) {
                                Text(item.title).font(.headline).lineLimit(3)
                                HStack {
                                    Text(item.feedName)
                                    if item.enqueued == true { Image(systemName: "checkmark.circle.fill").foregroundStyle(.teal) }
                                    Spacer()
                                    Text(Date(timeIntervalSince1970: item.firstSeenAt), style: .relative)
                                }.foregroundStyle(.secondary).font(.caption)
                            }.padding(.vertical, 4)
                        }
                    }
                    HStack {
                        Button("previous") { offset = max(0, offset - Client.pageSize) }.disabled(offset == 0)
                        Spacer()
                        Text("\(total) items").foregroundStyle(.secondary)
                        Spacer()
                        Button("next") { offset += Client.pageSize }.disabled(offset + page.items.count >= total)
                    }.buttonStyle(.borderless)
                } else { ProgressView("loading feeds…") }
            }
            .navigationTitle("RSS feeds")
            .searchable(text: $text, prompt: "search all titles")
            .onChange(of: text) { offset = 0 }
            .onChange(of: filter) { offset = 0 }
            .task(id: [text, filter.rawValue, String(offset)]) {
                page = nil
                error = nil
                do { try await Task.sleep(for: .milliseconds(300)) } catch { return }
                await refresh()
            }
            .refreshable { await refresh() }
        }
    }

    private func refresh() async {
        revision += 1
        let current = revision
        do {
            let update = try await client.feed(text, filter, offset: offset)
            if !Task.isCancelled && revision == current { page = update; error = nil }
        } catch { if !Task.isCancelled && revision == current { self.error = error.localizedDescription } }
    }
}

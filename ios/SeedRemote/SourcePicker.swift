import SwiftUI

struct FeedSelection: Hashable {
    var url = ""
    var name = ""

    var label: String {
        if !name.isEmpty { return name }
        return url.isEmpty ? "all sources" : url
    }
}

struct SourcePicker: View {
    let sources: [String: String]
    @Binding var selection: FeedSelection
    @Environment(\.dismiss) private var dismiss
    @State private var search = ""

    private var urls: [String] {
        Set(sources.values).sorted().filter { url in
            search.isEmpty || url.localizedCaseInsensitiveContains(search) ||
            sources.contains { $0.value == url && $0.key.localizedCaseInsensitiveContains(search) }
        }
    }

    var body: some View {
        NavigationStack {
            List {
                option(FeedSelection(), title: "all sources")
                ForEach(urls, id: \.self) { url in
                    Section {
                        option(FeedSelection(url: url), title: "all feeds from this URL")
                        ForEach(sources.keys.filter { sources[$0] == url }.sorted(), id: \.self) { name in
                            option(FeedSelection(url: url, name: name), title: name)
                        }
                    } header: {
                        Text(url).textCase(nil)
                    }
                }
            }
            .navigationTitle("RSS sources")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { Button("cancel") { dismiss() } }
            .searchable(text: $search, prompt: "search URL or feed name")
            .autocorrectionDisabled()
            .textInputAutocapitalization(.never)
        }
    }

    private func option(_ value: FeedSelection, title: String) -> some View {
        Button {
            selection = value
            dismiss()
        } label: {
            HStack {
                Text(title).foregroundStyle(.primary)
                Spacer()
                if selection == value { Image(systemName: "checkmark") }
            }
        }
    }
}

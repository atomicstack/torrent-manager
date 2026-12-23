import Foundation
import Security

struct RemoteError: LocalizedError {
    let message: String
    init(_ message: String) { self.message = message }
    var errorDescription: String? { message }
}

struct Profile: Codable {
    let server: String
    let ca: Data
    let identity: Data

    func endpoint() throws -> URL {
        guard let parts = URLComponents(string: server), parts.scheme == "https",
              let host = parts.host, !host.isEmpty, parts.user == nil, parts.password == nil,
              parts.query == nil, parts.fragment == nil, ["", "/"].contains(parts.path),
              (1...65535).contains(parts.port ?? 443), let url = parts.url else {
            throw RemoteError("use an HTTPS server address without a path, login or query.")
        }
        return url
    }
}

struct Pairing: Codable {
    let profile: Profile
    let password: String

    private static let key: [String: Any] = [
        kSecClass as String: kSecClassGenericPassword,
        kSecAttrService as String: "seedctl.pairing",
        kSecAttrAccount as String: "device"
    ]

    func save() throws {
        var item = Self.key
        item[kSecValueData as String] = try JSONEncoder().encode(self)
        item[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        guard SecItemAdd(item as CFDictionary, nil) == errSecSuccess else {
            throw RemoteError("could not save the connection in Keychain.")
        }
    }

    static func load() throws -> Pairing? {
        var query = key
        query[kSecReturnData as String] = true
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = result as? Data else {
            throw RemoteError("unlock this device to read Keychain.")
        }
        return try JSONDecoder().decode(Self.self, from: data)
    }

    // A Mac paired through Xcode can deliver a one-time credential directly
    // into the private, non-backed-up cache. Never replace a saved pairing.
    static func takeDelivery(from directory: URL = .cachesDirectory) throws -> Pairing? {
        let url = directory.appending(path: "seed-pairing.json")
        guard FileManager.default.fileExists(atPath: url.path) else { return nil }
        let data = try Data(contentsOf: url)
        try FileManager.default.removeItem(at: url)
        return try JSONDecoder().decode(Pairing.self, from: data)
    }

    static func forget() throws {
        let status = SecItemDelete(key as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else {
            throw RemoteError("could not remove the connection from Keychain.")
        }
    }
}

func readFile(_ url: URL, limit: Int) throws -> Data {
    let scoped = url.startAccessingSecurityScopedResource()
    defer { if scoped { url.stopAccessingSecurityScopedResource() } }
    let file = try FileHandle(forReadingFrom: url)
    defer { try? file.close() }
    guard let data = try file.read(upToCount: limit + 1), !data.isEmpty, data.count <= limit else {
        throw RemoteError("the file is empty or too large.")
    }
    return data
}

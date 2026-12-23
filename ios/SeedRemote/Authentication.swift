import Foundation
import Security

// Both ephemeral sessions share this origin. Never forward a client credential or
// a torrent body on redirects, even to another host signed by the same CA.
final class Authentication: NSObject, URLSessionDelegate, URLSessionTaskDelegate {
    private let origin: URL
    private let anchor: SecCertificate
    private let credential: URLCredential

    init(_ pairing: Pairing) throws {
        origin = try pairing.profile.endpoint()
        guard let cert = SecCertificateCreateWithData(nil, pairing.profile.ca as CFData) else {
            throw RemoteError("the profile has an invalid CA certificate.")
        }
        anchor = cert
        let options = [kSecImportExportPassphrase as String: pairing.password]
        var result: CFArray?
        guard !pairing.password.isEmpty,
              SecPKCS12Import(pairing.profile.identity as CFData, options as CFDictionary, &result) == errSecSuccess,
              let items = result as? [[String: Any]], items.count == 1,
              let identity = items[0][kSecImportItemIdentity as String] else {
            throw RemoteError("check the export password and device profile.")
        }
        credential = URLCredential(identity: identity as! SecIdentity, certificates: nil, persistence: .none)
    }

    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge)
        async -> (URLSession.AuthChallengeDisposition, URLCredential?) {
        let space = challenge.protectionSpace
        guard space.protocol == "https", space.host.lowercased() == origin.host?.lowercased(),
              space.port == (origin.port ?? 443), challenge.previousFailureCount == 0 else {
            return (.cancelAuthenticationChallenge, nil)
        }
        switch space.authenticationMethod {
        case NSURLAuthenticationMethodServerTrust:
            // Retain URLSession's SSL policy, including hostname verification.
            guard let trust = space.serverTrust,
                  SecTrustSetAnchorCertificates(trust, [anchor] as CFArray) == errSecSuccess,
                  SecTrustSetAnchorCertificatesOnly(trust, true) == errSecSuccess,
                  SecTrustSetNetworkFetchAllowed(trust, false) == errSecSuccess,
                  SecTrustEvaluateWithError(trust, nil) else {
                return (.cancelAuthenticationChallenge, nil)
            }
            return (.useCredential, URLCredential(trust: trust))
        case NSURLAuthenticationMethodClientCertificate:
            return (.useCredential, credential)
        default:
            return (.cancelAuthenticationChallenge, nil)
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest) async -> URLRequest? { nil }
}

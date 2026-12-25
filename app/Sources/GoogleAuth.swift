import AppKit
import CryptoKit
import Foundation
import Network

/// Google sign-in for desktop apps: the system browser + a one-shot local
/// web server on 127.0.0.1 (the "loopback" flow) with PKCE.
enum GoogleAuth {
    /// Full access lets Finder rename, move, make folders and trash on Drive.
    static let scopeFull = "https://www.googleapis.com/auth/drive"
    static let scopeReadOnly = "https://www.googleapis.com/auth/drive.readonly"

    struct Tokens {
        let accessToken: String
        let refreshToken: String?
        let expiresIn: Double
        let scope: String

        var canWrite: Bool { scope.split(separator: " ").contains { $0 == GoogleAuth.scopeFull } }
        var canRead: Bool { canWrite || scope.split(separator: " ").contains { $0 == GoogleAuth.scopeReadOnly } }
    }

    enum AuthError: LocalizedError {
        case denied(String), timedOut, exchange(String), revoked
        var errorDescription: String? {
            switch self {
            case .denied(let e): return "Google sign-in was cancelled (\(e))."
            case .timedOut: return "Google sign-in timed out. Try again."
            case .exchange(let e): return "Google sign-in failed: \(e)"
            case .revoked: return "This Google sign-in has expired. Sign in again under Accounts & Settings."
            }
        }
    }

    /// Cancelling the task ends the wait for the browser.
    static func signIn(clientID: String, clientSecret: String, loginHint: String? = nil) async throws -> Tokens {
        let verifier = randomURLSafe(64)
        let challenge = base64url(Data(SHA256.hash(data: Data(verifier.utf8))))
        let state = randomURLSafe(24)
        let server = try LoopbackServer(state: state)
        let port = try await server.start()
        defer { server.stop() }
        let redirect = "http://127.0.0.1:\(port)"

        var c = URLComponents(string: "https://accounts.google.com/o/oauth2/v2/auth")!
        c.queryItems = [
            .init(name: "client_id", value: clientID),
            .init(name: "redirect_uri", value: redirect),
            .init(name: "response_type", value: "code"),
            // Ask for both: Google's consent page lists them as separate boxes, so the
            // person picks there. Unticking "edit" leaves the account read-only.
            .init(name: "scope", value: "\(scopeFull) \(scopeReadOnly)"),
            .init(name: "code_challenge", value: challenge),
            .init(name: "code_challenge_method", value: "S256"),
            .init(name: "access_type", value: "offline"),
            .init(name: "prompt", value: loginHint == nil ? "consent select_account" : "consent"),
            .init(name: "state", value: state),
        ]
        if let loginHint { c.queryItems?.append(.init(name: "login_hint", value: loginHint)) }
        await MainActor.run { _ = NSWorkspace.shared.open(c.url!) }
        let code = try await server.waitForCode()
        return try await tokenRequest([
            "code": code, "client_id": clientID, "client_secret": clientSecret,
            "redirect_uri": redirect, "grant_type": "authorization_code", "code_verifier": verifier,
        ])
    }

    static func refresh(clientID: String, clientSecret: String, refreshToken: String) async throws -> Tokens {
        try await tokenRequest([
            "client_id": clientID, "client_secret": clientSecret,
            "refresh_token": refreshToken, "grant_type": "refresh_token",
        ])
    }

    private static func tokenRequest(_ form: [String: String]) async throws -> Tokens {
        var req = URLRequest(url: URL(string: "https://oauth2.googleapis.com/token")!)
        req.httpMethod = "POST"
        req.setValue("application/x-www-form-urlencoded", forHTTPHeaderField: "Content-Type")
        req.httpBody = form.map { "\($0.key)=\(formEscape($0.value))" }.joined(separator: "&").data(using: .utf8)
        let (data, resp) = try await URLSession.shared.data(for: req)
        let obj = (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:]
        guard (resp as? HTTPURLResponse)?.statusCode == 200, let access = obj["access_token"] as? String else {
            if obj["error"] as? String == "invalid_grant", form["grant_type"] == "refresh_token" { throw AuthError.revoked }
            let msg = (obj["error_description"] as? String) ?? (obj["error"] as? String)
                ?? String(decoding: data, as: UTF8.self)
            throw AuthError.exchange(msg)
        }
        return Tokens(accessToken: access, refreshToken: obj["refresh_token"] as? String,
                      expiresIn: (obj["expires_in"] as? Double) ?? 3600,
                      scope: (obj["scope"] as? String) ?? "")
    }

    static func formEscape(_ s: String) -> String {
        var allowed = CharacterSet.alphanumerics
        allowed.insert(charactersIn: "-._~")
        return s.addingPercentEncoding(withAllowedCharacters: allowed) ?? s
    }

    static func randomURLSafe(_ n: Int) -> String {
        var bytes = [UInt8](repeating: 0, count: n)
        _ = SecRandomCopyBytes(kSecRandomDefault, n, &bytes)
        return String(base64url(Data(bytes)).prefix(n))
    }

    static func base64url(_ d: Data) -> String {
        d.base64EncodedString().replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
    }
}

/// Accepts the single browser redirect carrying ?code=…&state=….
final class LoopbackServer: @unchecked Sendable {
    private let listener: NWListener
    private let queue = DispatchQueue(label: "isamount.oauth")
    private let state: String
    private var waiter: CheckedContinuation<String, Error>?
    private var result: Result<String, Error>?

    init(state: String) throws {
        let params = NWParameters.tcp
        params.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .any)
        listener = try NWListener(using: params)
        self.state = state
    }

    func start() async throws -> UInt16 {
        try await withCheckedThrowingContinuation { (cont: CheckedContinuation<UInt16, Error>) in
            var resumed = false
            listener.stateUpdateHandler = { [weak self] st in
                guard let self, !resumed else { return }
                switch st {
                case .ready:
                    resumed = true
                    cont.resume(returning: self.listener.port?.rawValue ?? 0)
                case .failed(let e):
                    resumed = true
                    cont.resume(throwing: e)
                default: break
                }
            }
            listener.newConnectionHandler = { [weak self] conn in self?.handle(conn) }
            listener.start(queue: queue)
            queue.asyncAfter(deadline: .now() + 300) { [weak self] in
                self?.deliver(.failure(GoogleAuth.AuthError.timedOut))
            }
        }
    }

    func waitForCode() async throws -> String {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { cont in
                queue.async {
                    if let r = self.result { cont.resume(with: r) } else { self.waiter = cont }
                }
            }
        } onCancel: {
            queue.async { self.deliver(.failure(CancellationError())) }
        }
    }

    func stop() { listener.cancel() }

    private func deliver(_ r: Result<String, Error>) {
        guard result == nil else { return }
        result = r
        waiter?.resume(with: r)
        waiter = nil
    }

    private func handle(_ conn: NWConnection) {
        conn.start(queue: queue)
        conn.receive(minimumIncompleteLength: 1, maximumLength: 65536) { [weak self] data, _, _, _ in
            guard let self else { return }
            let request = String(decoding: data ?? Data(), as: UTF8.self)
            let target = request.split(separator: " ").dropFirst().first.map(String.init) ?? "/"
            let items = URLComponents(string: "http://127.0.0.1" + target)?.queryItems ?? []
            func q(_ k: String) -> String? { items.first { $0.name == k }?.value }

            var body = "<h2>ISA Mount</h2><p>Nothing to see here.</p>"
            var status = "404 Not Found"
            if q("state") != self.state {
                // Not Google's answer to this sign-in (an old tab, a favicon, another program): keep waiting.
            } else if let err = q("error") {
                status = "200 OK"
                body = page("Sign-in cancelled", "You can close this tab and try again in ISA Mount.")
                self.deliver(.failure(GoogleAuth.AuthError.denied(err)))
            } else if let code = q("code") {
                status = "200 OK"
                body = page("You're signed in", "You can close this tab and go back to ISA Mount.")
                self.deliver(.success(code))
            }
            let resp = "HTTP/1.1 \(status)\r\nContent-Type: text/html; charset=utf-8\r\nConnection: close\r\nContent-Length: \(body.utf8.count)\r\n\r\n\(body)"
            conn.send(content: resp.data(using: .utf8), completion: .contentProcessed { _ in conn.cancel() })
        }
    }

    private func page(_ title: String, _ text: String) -> String {
        """
        <!doctype html><meta charset="utf-8"><title>ISA Mount</title>
        <body style="font-family:-apple-system,sans-serif;display:grid;place-items:center;height:90vh;color:#222">
        <div style="text-align:center"><h1 style="font-weight:600">\(title)</h1><p>\(text)</p></div></body>
        """
    }
}

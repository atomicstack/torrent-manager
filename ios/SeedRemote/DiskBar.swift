import SwiftUI

enum DiskLevel { case ok, warn, crit }

// seedctl's latest filesystem reading from GET /v1/disk.
struct DiskUsage: Decodable {
    let totalBytes, freeBytes: Int64
    let checkedAt: TimeInterval

    // The seed host's disk is ~9 TiB and normally sits near 99% full, so the
    // warning levels follow free space, not the percentage.
    static let warnFree: Int64 = 100 << 30
    static let critFree: Int64 = 25 << 30
    static let staleAfter: TimeInterval = 5 * 60

    private var free: Int64 { min(max(freeBytes, 0), max(totalBytes, 0)) }

    var usedFraction: Double {
        totalBytes > 0 ? Double(totalBytes - free) / Double(totalBytes) : 0
    }

    var level: DiskLevel {
        free < Self.critFree ? .crit : free < Self.warnFree ? .warn : .ok
    }

    // Hide a reading seedctl stopped refreshing instead of showing it as current.
    func isUsable(at now: Date = .now) -> Bool {
        totalBytes > 0 && now.timeIntervalSince1970 - checkedAt <= Self.staleAfter
    }
}

struct DiskBar: View {
    let usage: DiskUsage

    private var tint: Color {
        switch usage.level {
        case .ok: .indigo
        case .warn: .orange
        case .crit: .red
        }
    }

    var body: some View {
        HStack(spacing: 10) {
            Label("disk", systemImage: "internaldrive").foregroundStyle(.secondary)
            ProgressView(value: usage.usedFraction).tint(tint)
            Text("\(bytes(max(usage.freeBytes, 0))) free")
                .monospacedDigit()
                .foregroundStyle(usage.level == .ok ? Color.secondary : tint)
        }
        .font(.subheadline)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("disk, \(bytes(max(usage.freeBytes, 0))) free of \(bytes(usage.totalBytes))")
    }
}

import XCTest
@testable import SyncRecorderCore

final class MeetingPlanTests: XCTestCase {
    func testSegmentSecondsSubtractsHalfMinute() {
        XCTAssertEqual(MeetingPlan.segmentSeconds(audioMaxMinutes: 60), 3570)
        XCTAssertEqual(MeetingPlan.segmentSeconds(audioMaxMinutes: 1), 30)
    }

    func testDefaultTitleUsesSourceLabel() {
        let date = Date(timeIntervalSince1970: 0)
        XCTAssertTrue(MeetingPlan.title(source: .mic, startedAt: date).hasPrefix("Встреча "))
        XCTAssertTrue(MeetingPlan.title(source: .call, startedAt: date).hasPrefix("Созвон "))
    }

    func testPartTitleAndFileName() {
        XCTAssertEqual(MeetingPlan.partTitle("Созвон", part: 1), "Созвон")
        XCTAssertEqual(MeetingPlan.partTitle("Созвон", part: 2), "Созвон · часть 2")
        XCTAssertEqual(MeetingPlan.partFileName("Созвон: тест/1", part: 1), "Созвон тест 1.m4a")
        XCTAssertEqual(MeetingPlan.partFileName("Созвон", part: 3), "Созвон · часть 3.m4a")
    }

    func testDurationFormatting() {
        XCTAssertEqual(MeetingPlan.duration(0), "00:00")
        XCTAssertEqual(MeetingPlan.duration(65_000), "01:05")
        XCTAssertEqual(MeetingPlan.duration(3_725_000), "1:02:05")
    }

    func testDelaySamplesFromHostTimes() {
        // 100 мс при 48 кГц — 4800 отсчётов; более ранний старт задержки не даёт.
        XCTAssertEqual(AudioMix.delaySamples(earlyStartNs: 0, lateStartNs: 100_000_000, sampleRate: 48_000), 4800)
        XCTAssertEqual(AudioMix.delaySamples(earlyStartNs: 100, lateStartNs: 50, sampleRate: 48_000), 0)
    }

    func testMixClampsToRange() {
        var base: [Float] = [0.9, -0.9, 0.1]
        let extra: [Float] = [0.5, -0.5, 0.2]
        base.withUnsafeMutableBufferPointer { ptr in
            AudioMix.mix(base: ptr.baseAddress!, count: 3, extra: extra, extraCount: 3)
        }
        XCTAssertEqual(base[0], 1, accuracy: 0.0001)
        XCTAssertEqual(base[1], -1, accuracy: 0.0001)
        XCTAssertEqual(base[2], 0.3, accuracy: 0.0001)
    }
}

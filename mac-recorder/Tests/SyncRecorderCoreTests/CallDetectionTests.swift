import XCTest
@testable import SyncRecorderCore

final class CallDetectionTests: XCTestCase {
    private func process(_ pid: Int32, _ bundle: String?, input: Bool = false, output: Bool = false) -> AudioProcessSnapshot {
        AudioProcessSnapshot(pid: pid, bundleID: bundle, appName: bundle, isRunningInput: input, isRunningOutput: output)
    }

    func testKnownMeetingAppWithMicIsCandidate() {
        let snapshots = [process(1, "us.zoom.xos", input: true)]
        let candidates = CallDetection.candidates(snapshots: snapshots, ownPID: 99, includeUnknownWithMic: false)
        XCTAssertEqual(candidates.first?.pids, [1])
    }

    func testKnownMeetingAppWithOutputOnlyIsCandidate() {
        let snapshots = [process(1, "ru.yandex.desktop.telemost", output: true)]
        let candidates = CallDetection.candidates(snapshots: snapshots, ownPID: 99, includeUnknownWithMic: false)
        XCTAssertEqual(candidates.count, 1)
    }

    func testBrowserNeedsActiveMicrophone() {
        let idle = [process(1, "com.google.Chrome", output: true)]
        XCTAssertTrue(CallDetection.candidates(snapshots: idle, ownPID: 99, includeUnknownWithMic: false).isEmpty)

        let talking = [process(1, "com.google.Chrome", input: true)]
        XCTAssertEqual(CallDetection.candidates(snapshots: talking, ownPID: 99, includeUnknownWithMic: false).count, 1)
    }

    func testOwnProcessExcluded() {
        let snapshots = [process(99, "us.zoom.xos", input: true)]
        XCTAssertTrue(CallDetection.candidates(snapshots: snapshots, ownPID: 99, includeUnknownWithMic: true).isEmpty)
    }

    func testUnknownAppOnlyWhenEnabled() {
        let snapshots = [process(1, "com.example.dictaphone", input: true)]
        XCTAssertTrue(CallDetection.candidates(snapshots: snapshots, ownPID: 99, includeUnknownWithMic: false).isEmpty)
        XCTAssertEqual(CallDetection.candidates(snapshots: snapshots, ownPID: 99, includeUnknownWithMic: true).count, 1)
    }

    func testTrackerPromptsOnceAndAutoStopsAfterGrace() {
        var tracker = CallSessionTracker()
        tracker.stopGraceSeconds = 5
        tracker.endGraceSeconds = 10
        let candidate = CallCandidate(bundleID: "us.zoom.xos", appName: "Zoom", pids: [1])
        let t0 = Date(timeIntervalSince1970: 1000)

        XCTAssertEqual(tracker.tick(candidates: [candidate], talking: true, recordingFromPrompt: true, now: t0), .prompt(candidate))
        // Тот же созвон — повторно не подсказываем.
        XCTAssertNil(tracker.tick(candidates: [candidate], talking: true, recordingFromPrompt: true, now: t0.addingTimeInterval(2)))
        // Тишина короче паузы — запись не рвём (переподключение).
        XCTAssertNil(tracker.tick(candidates: [candidate], talking: false, recordingFromPrompt: true, now: t0.addingTimeInterval(3)))
        XCTAssertEqual(tracker.tick(candidates: [candidate], talking: false, recordingFromPrompt: true, now: t0.addingTimeInterval(9)), .stopRecording)
    }

    func testTrackerDoesNotAutoStopManualRecording() {
        var tracker = CallSessionTracker()
        let candidate = CallCandidate(bundleID: "us.zoom.xos", appName: "Zoom", pids: [1])
        let t0 = Date(timeIntervalSince1970: 1000)
        _ = tracker.tick(candidates: [candidate], talking: true, recordingFromPrompt: false, now: t0)
        XCTAssertNil(tracker.tick(candidates: [candidate], talking: false, recordingFromPrompt: false, now: t0.addingTimeInterval(60)))
    }

    func testTrackerFinishesAfterCandidateDisappears() {
        var tracker = CallSessionTracker()
        tracker.endGraceSeconds = 10
        let candidate = CallCandidate(bundleID: "us.zoom.xos", appName: "Zoom", pids: [1])
        let t0 = Date(timeIntervalSince1970: 1000)
        _ = tracker.tick(candidates: [candidate], talking: true, recordingFromPrompt: false, now: t0)
        // Первый пустой опрос только ставит точку отсчёта паузы.
        XCTAssertNil(tracker.tick(candidates: [], talking: false, recordingFromPrompt: false, now: t0.addingTimeInterval(5)))
        XCTAssertEqual(tracker.tick(candidates: [], talking: false, recordingFromPrompt: false, now: t0.addingTimeInterval(16)), .finished)
        // После окончания тот же созвон подскажет снова.
        XCTAssertEqual(tracker.tick(candidates: [candidate], talking: true, recordingFromPrompt: false, now: t0.addingTimeInterval(17)), .prompt(candidate))
    }
}

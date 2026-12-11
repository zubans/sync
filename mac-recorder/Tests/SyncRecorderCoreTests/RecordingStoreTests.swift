import XCTest
@testable import SyncRecorderCore

final class RecordingStoreTests: XCTestCase {
    private var temp: URL!
    private var store: RecordingStore!

    override func setUpWithError() throws {
        temp = FileManager.default.temporaryDirectory
            .appendingPathComponent("SyncRecorderTests-\(UUID().uuidString)", isDirectory: true)
        store = RecordingStore(folder: temp.appendingPathComponent("Записи разговоров", isDirectory: true))
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: temp)
    }

    private func makeUnsorted(title: String = "Созвон тест", parts: Int = 2) -> Recording {
        var recording = store.create(source: .call)
        recording.title = title
        recording.status = Recording.statusUnsorted
        recording.durationMs = 65_000
        store.save(recording)
        for part in 1...parts {
            FileManager.default.createFile(atPath: store.partURL(id: recording.id, part: part).path,
                                           contents: Data([UInt8(part)]))
        }
        return recording
    }

    func testCreateAndListUnsorted() {
        let recording = store.create(source: .call, detectedBundleID: "us.zoom.xos")
        XCTAssertEqual(store.load(id: recording.id)?.detectedBundleID, "us.zoom.xos")
        XCTAssertTrue(store.unsorted().isEmpty)

        var done = recording
        done.status = Recording.statusUnsorted
        store.save(done)
        XCTAssertEqual(store.unsorted().map(\.id), [recording.id])
    }

    func testKeepMovesPartsToFolderWithPartNames() {
        let recording = makeUnsorted()
        let written = store.keep(id: recording.id, title: "Созвон тест")
        XCTAssertEqual(written.map(\.lastPathComponent), ["Созвон тест.m4a", "Созвон тест · часть 2.m4a"])
        XCTAssertTrue(written.allSatisfy { FileManager.default.fileExists(atPath: $0.path) })
        XCTAssertNil(store.load(id: recording.id))
    }

    func testKeepOnCollisionAddsSuffix() throws {
        try FileManager.default.createDirectory(at: store.folder, withIntermediateDirectories: true)
        FileManager.default.createFile(atPath: store.folder.path + "/Созвон тест.m4a", contents: Data())
        let recording = makeUnsorted(parts: 1)
        let written = store.keep(id: recording.id, title: "Созвон тест")
        XCTAssertEqual(written.first?.lastPathComponent, "Созвон тест (2).m4a")
    }

    func testSendToProjectMovesPartsAndWritesPending() {
        let recording = makeUnsorted(parts: 2)
        let uploads = temp.appendingPathComponent("kb-meetings", isDirectory: true)
        let moved = store.sendToProject(id: recording.id, projectSlug: "sync", title: "Созвон тест", uploadsDir: uploads)
        XCTAssertEqual(moved.count, 2)
        XCTAssertNil(store.load(id: recording.id))

        let pending = MeetingUploads.pending(in: uploads)
        XCTAssertEqual(pending.count, 2)
        let first = MeetingUploads.load(forAudio: pending[0])
        XCTAssertEqual(first?.projectSlug, "sync")
        XCTAssertEqual(first?.title, "Созвон тест")
        XCTAssertEqual(MeetingUploads.load(forAudio: pending[1])?.title, "Созвон тест · часть 2")
    }

    func testDeleteRemovesFolder() {
        let recording = makeUnsorted()
        store.delete(id: recording.id)
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.dir(id: recording.id).path))
    }

    func testRecoverInterruptedDeletesEmptyRecording() {
        let recording = store.create(source: .mic)
        store.recoverInterrupted()
        XCTAssertNil(store.load(id: recording.id))
    }
}

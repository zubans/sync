import AppKit
import CoreAudio
import Foundation

public enum CoreAudioError: Error, LocalizedError {
    case status(OSStatus, String)

    public var errorDescription: String? {
        switch self {
        case .status(let status, let what):
            return String(format: "%@ (OSStatus %d)", what, status)
        }
    }
}

/// Чтение свойств CoreAudio-объектов (процессы, устройства, tap-ы) одним местом.
enum AudioObjectReader {
    static func propertySize(_ objectID: AudioObjectID, selector: AudioObjectPropertySelector) throws -> UInt32 {
        var address = AudioObjectPropertyAddress(mSelector: selector,
                                                 mScope: kAudioObjectPropertyScopeGlobal,
                                                 mElement: kAudioObjectPropertyElementMain)
        var size: UInt32 = 0
        let status = AudioObjectGetPropertyDataSize(objectID, &address, 0, nil, &size)
        guard status == noErr else { throw CoreAudioError.status(status, "размер свойства \(selector)") }
        return size
    }

    static func data<T>(_ objectID: AudioObjectID, selector: AudioObjectPropertySelector, as type: T.Type) throws -> T {
        var address = AudioObjectPropertyAddress(mSelector: selector,
                                                 mScope: kAudioObjectPropertyScopeGlobal,
                                                 mElement: kAudioObjectPropertyElementMain)
        let value = UnsafeMutablePointer<T>.allocate(capacity: 1)
        defer { value.deallocate() }
        var size = UInt32(MemoryLayout<T>.size)
        let status = AudioObjectGetPropertyData(objectID, &address, 0, nil, &size, value)
        guard status == noErr else { throw CoreAudioError.status(status, "значение свойства \(selector)") }
        return value.pointee
    }

    static func string(_ objectID: AudioObjectID, selector: AudioObjectPropertySelector) -> String? {
        let stored: CFString? = (try? data(objectID, selector: selector, as: CFString?.self)) ?? nil
        return stored.map { $0 as String }
    }

    static func bool(_ objectID: AudioObjectID, selector: AudioObjectPropertySelector) -> Bool {
        let value: UInt32? = try? data(objectID, selector: selector, as: UInt32.self)
        return value != 0
    }
}

/// Перечисление аудио-процессов через CoreAudio — источник снимков для поиска созвона
/// и AudioObjectID процессов для захвата системного звука по процессу (CoreAudio Tap).
public enum AudioProcesses {
    /// Все процессы, известные CoreAudio (только с аудио-объектами; у спящего приложения объекта может не быть).
    public static func snapshots() -> [AudioProcessSnapshot] {
        guard let ids = processObjectIDs() else { return [] }
        return ids.compactMap { objectID in
            let pid: pid_t? = try? AudioObjectReader.data(objectID, selector: kAudioProcessPropertyPID, as: pid_t.self)
            guard let pid else { return nil }
            let bundleID = AudioObjectReader.string(objectID, selector: kAudioProcessPropertyBundleID)
            let appName = NSRunningApplication(processIdentifier: pid)?.localizedName
            return AudioProcessSnapshot(
                pid: pid,
                bundleID: bundleID,
                appName: appName,
                isRunningInput: AudioObjectReader.bool(objectID, selector: kAudioProcessPropertyIsRunningInput),
                isRunningOutput: AudioObjectReader.bool(objectID, selector: kAudioProcessPropertyIsRunningOutput)
            )
        }
    }

    public static func processObjectIDs() -> [AudioObjectID]? {
        do {
            let size = try AudioObjectReader.propertySize(AudioObjectID(kAudioObjectSystemObject),
                                                          selector: kAudioHardwarePropertyProcessObjectList)
            let count = Int(size) / MemoryLayout<AudioObjectID>.size
            var address = AudioObjectPropertyAddress(mSelector: kAudioHardwarePropertyProcessObjectList,
                                                     mScope: kAudioObjectPropertyScopeGlobal,
                                                     mElement: kAudioObjectPropertyElementMain)
            var ids = [AudioObjectID](repeating: kAudioObjectUnknown, count: count)
            var dataSize = size
            let status = ids.withUnsafeMutableBufferPointer { buffer in
                AudioObjectGetPropertyData(AudioObjectID(kAudioObjectSystemObject), &address, 0, nil, &dataSize, buffer.baseAddress!)
            }
            guard status == noErr else { return nil }
            return ids
        } catch {
            return nil
        }
    }

    /// AudioObjectID процессов по PID — для tap-а на конкретное приложение созвона.
    public static func objectIDs(forPIDs pids: [Int32]) -> [AudioObjectID] {
        guard let all = processObjectIDs() else { return [] }
        let wanted = Set(pids)
        return all.filter { objectID in
            let pid: pid_t? = try? AudioObjectReader.data(objectID, selector: kAudioProcessPropertyPID, as: pid_t.self)
            return pid.map { wanted.contains($0) } ?? false
        }
    }

    /// AudioObjectID нашего процесса — исключается из tap-а и из поиска созвона.
    public static func ownObjectID() -> AudioObjectID? {
        objectIDs(forPIDs: [ProcessInfo.processInfo.processIdentifier]).first
    }

    /// Снимки для `CallDetection` (имена приложений догружаются из NSWorkspace по PID).
    public static func snapshotsWithNames() -> [AudioProcessSnapshot] {
        snapshots()
    }
}

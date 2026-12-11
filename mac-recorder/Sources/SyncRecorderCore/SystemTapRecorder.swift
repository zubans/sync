import AVFoundation
import CoreAudio
import Foundation
import os

public enum SystemTapError: Error, LocalizedError {
    case unavailable(String)
    case status(OSStatus, String)

    public var errorDescription: String? {
        switch self {
        case .unavailable(let message): return "Захват системного звука недоступен: \(message)"
        case .status(let status, let what): return String(format: "%@ (OSStatus %d)", what, status)
        }
    }
}

/// Что захватываем системным звуком (голоса собеседников):
/// процессы приложения созвона — предпочтительно; иначе весь системный звук, кроме нашего процесса.
public enum SystemTapMode {
    case processes([AudioObjectID])
    case bundleIDs([String])
    case globalExcludingSelf
}

/// Системный звук через CoreAudio Process Tap (macOS 14.2+): tap создаётся на процессы
/// приложения созвона, звук продолжает идти в динамики (`CATapUnmuted`), а копию мы читаем
/// через aggregate-устройство с одним входом — самим tap-ом. Драйверы вида BlackHole не нужны,
/// разрешение «Запись экрана» — тоже: tap — аудио-API, а не захват экрана.
///
/// С macOS 26 tap можно создавать по bundle ID (`bundleIDs` + восстановление процессов) —
/// тогда не пропускаем вспомогательные процессы браузера/Zoom, появившиеся после старта.
public final class SystemTapRecorder {
    private let fileURL: URL
    private let queue = DispatchQueue(label: "sync-recorder.system")
    private var tapID: AudioObjectID = kAudioObjectUnknown
    private var aggregateID: AudioObjectID = kAudioObjectUnknown
    private var ioProcID: AudioDeviceIOProcID?
    private var file: AVAudioFile?
    private var converter: AudioConverterToCommon?
    public private(set) var startedHostNs: UInt64?
    /// Диагностика: сколько буферов пришло из IOProc и сколько конвертер сумел записать.
    public private(set) var receivedBuffers = 0
    public private(set) var writtenBuffers = 0
    private let countersLock = OSAllocatedUnfairLock()
    private static let log = Logger(subsystem: "local.sync-recorder", category: "system-tap")

    public init(fileURL: URL) {
        self.fileURL = fileURL
    }

    /// Проверка доступности: создать и сразу уничтожить tap без записи.
    public static func verifyAvailable(mode: SystemTapMode) -> Result<Void, Error> {
        let recorder = SystemTapRecorder(fileURL: URL(fileURLWithPath: "/tmp/sync-recorder-tap-probe.caf"))
        do {
            try recorder.start(mode: mode, writingFile: false)
            recorder.stop()
            return .success(())
        } catch {
            recorder.stop()
            return .failure(error)
        }
    }

    public func start(mode: SystemTapMode, writingFile: Bool = true) throws {
        guard #available(macOS 14.2, *) else {
            throw SystemTapError.unavailable("нужна macOS 14.2 или новее")
        }
        let description = try makeDescription(mode: mode)
        description.name = "SyncRecorder tap"
        description.isPrivate = true
        description.muteBehavior = .unmuted

        var newTapID: AudioObjectID = kAudioObjectUnknown
        var status = AudioHardwareCreateProcessTap(description, &newTapID)
        guard status == noErr else {
            throw SystemTapError.status(status, "не удалось создать tap системного звука")
        }
        tapID = newTapID

        // Формат tap-а нужен конвертеру при первых буферах.
        let tapFormat = try tapAudioFormat()
        cachedTapFormat = tapFormat
        if ProcessInfo.processInfo.environment["SYNC_RECORDER_DEBUG"] != nil {
            Self.log.debug("tap format: \(tapFormat, privacy: .public)")
        }

        // Aggregate-устройство, чей единственный вход — сам tap.
        guard let tapUID = AudioObjectReader.string(tapID, selector: kAudioTapPropertyUID) else {
            throw SystemTapError.unavailable("у tap-а нет UID")
        }
        let aggregateDescription: [String: Any] = [
            kAudioAggregateDeviceNameKey: "SyncRecorder tap",
            kAudioAggregateDeviceUIDKey: "local.sync-recorder.tap-\(UUID().uuidString)",
            kAudioAggregateDeviceIsPrivateKey: true,
            kAudioAggregateDeviceTapListKey: [
                [
                    kAudioSubTapUIDKey: tapUID,
                    kAudioAggregateDeviceTapAutoStartKey: true,
                ]
            ],
        ]
        status = AudioHardwareCreateAggregateDevice(aggregateDescription as CFDictionary, &aggregateID)
        guard status == noErr else {
            throw SystemTapError.status(status, "не удалось создать aggregate-устройство tap-а")
        }

        if writingFile {
            do {
                file = try AVAudioFile(forWriting: fileURL, settings: RecorderAudioFormat.settings(),
                                       commonFormat: .pcmFormatFloat32, interleaved: false)
            } catch {
                throw SystemTapError.unavailable("не удалось открыть файл системного звука: \(error.localizedDescription)")
            }
            converter = AudioConverterToCommon(inputFormat: tapFormat)
        }
        startedHostNs = nil

        var procID: AudioDeviceIOProcID?
        let refcon = Unmanaged.passUnretained(self).toOpaque()
        status = AudioDeviceCreateIOProcID(aggregateID, systemTapIOProc, refcon, &procID)
        guard status == noErr, let procID else {
            throw SystemTapError.status(status, "не удалось создать IOProc tap-а")
        }
        ioProcID = procID
        status = AudioDeviceStart(aggregateID, ioProcID)
        guard status == noErr else {
            throw SystemTapError.status(status, "не удалось запустить tap")
        }
    }

    public func stop() {
        if aggregateID != kAudioObjectUnknown, let ioProcID {
            AudioDeviceStop(aggregateID, ioProcID)
            queue.sync {}
            AudioDeviceDestroyIOProcID(aggregateID, ioProcID)
            self.ioProcID = nil
        }
        if aggregateID != kAudioObjectUnknown {
            AudioHardwareDestroyAggregateDevice(aggregateID)
            aggregateID = kAudioObjectUnknown
        }
        if tapID != kAudioObjectUnknown {
            if #available(macOS 14.2, *) {
                AudioHardwareDestroyProcessTap(tapID)
            }
            tapID = kAudioObjectUnknown
        }
        file = nil
        converter = nil
    }

    deinit {
        stop()
    }

    // MARK: - Описание tap-а

    private func makeDescription(mode: SystemTapMode) throws -> CATapDescription {
        switch mode {
        case .processes(let ids):
            guard !ids.isEmpty else { throw SystemTapError.unavailable("нет аудио-процессов приложения созвона") }
            let description = CATapDescription(monoMixdownOfProcesses: ids)
            description.isMono = true
            return description
        case .bundleIDs(let bundleIDs):
            if #available(macOS 26.0, *), !bundleIDs.isEmpty {
                let description = CATapDescription()
                description.bundleIDs = bundleIDs
                description.isMono = true
                description.isProcessRestoreEnabled = true
                return description
            }
            // Старее 26: по PID процессов этих приложений.
            let pids = AudioProcesses.snapshots()
                .filter { snapshot in bundleIDs.contains(snapshot.bundleID ?? "") }
                .map(\.pid)
            let ids = AudioProcesses.objectIDs(forPIDs: pids)
            let description = CATapDescription(monoMixdownOfProcesses: ids)
            description.isMono = true
            return description
        case .globalExcludingSelf:
            let own = AudioProcesses.ownObjectID()
            let description = CATapDescription(monoGlobalTapButExcludeProcesses:
                                                own.map { [$0] } ?? [])
            description.isMono = true
            // Страховка: инициализатор обязан выставить exclusive, но явно фиксируем семантику —
            // tap всех процессов, кроме перечисленных (нашего).
            description.processes = own.map { [$0] } ?? []
            description.isExclusive = true
            return description
        }
    }

    private func tapAudioFormat() throws -> AVAudioFormat {
        var asbd = AudioStreamBasicDescription()
        var address = AudioObjectPropertyAddress(mSelector: kAudioTapPropertyFormat,
                                                 mScope: kAudioObjectPropertyScopeGlobal,
                                                 mElement: kAudioObjectPropertyElementMain)
        var size = UInt32(MemoryLayout<AudioStreamBasicDescription>.size)
        let status = AudioObjectGetPropertyData(tapID, &address, 0, nil, &size, &asbd)
        guard status == noErr else { throw SystemTapError.status(status, "не удалось прочитать формат tap-а") }
        guard let format = AVAudioFormat(streamDescription: &asbd) else {
            throw SystemTapError.unavailable("не читается формат tap-а")
        }
        return format
    }

    // MARK: - Поток IOProc

    fileprivate func handle(input: UnsafePointer<AudioBufferList>, hostTime: UInt64) {
        // Копируем буферы прямо в колбэке (дальше очередь), колбэк обязан быть коротким.
        let copies = copyBuffers(input)
        queue.async { [weak self] in
            guard let self, let file = self.file, let converter = self.converter else { return }
            if self.startedHostNs == nil {
                self.startedHostNs = hostTime
            }
            countersLock.withLock { self.receivedBuffers += copies.count }
            for buffer in copies {
                for converted in converter.convert(buffer) {
                    do {
                        try file.write(from: converted)
                        countersLock.withLock { self.writtenBuffers += 1 }
                    } catch {
                        Self.log.error("write failed: \(error.localizedDescription, privacy: .public)")
                    }
                }
            }
        }
    }

    private func copyBuffers(_ list: UnsafePointer<AudioBufferList>) -> [AVAudioPCMBuffer] {
        // Формат tap-а моно: один буфер в списке; на всякий случай берём все буферы списка.
        guard let format = cachedTapFormat else { return [] }
        let bytesPerFrame = Int(format.streamDescription.pointee.mBytesPerFrame)
        guard bytesPerFrame > 0 else { return [] }

        var result: [AVAudioPCMBuffer] = []
        let buffers = UnsafeMutableAudioBufferListPointer(UnsafeMutablePointer<AudioBufferList>(mutating: list))
        for index in 0..<buffers.count {
            let audioBuffer = buffers[index]
            let frames = AVAudioFrameCount(Int(audioBuffer.mDataByteSize) / bytesPerFrame)
            guard audioBuffer.mData != nil, frames > 0,
                  let buffer = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: frames) else { continue }
            buffer.frameLength = frames
            memcpy(buffer.mutableAudioBufferList.pointee.mBuffers.mData, audioBuffer.mData, Int(audioBuffer.mDataByteSize))
            result.append(buffer)
        }
        return result
    }

    /// Формат входных буферов; кэшируем на старте из свойства tap-а.
    private var cachedTapFormat: AVAudioFormat?
}

/// C-колбэк IOProc aggregate-устройства. Контекст — сам рекордер (живёт дольше записи:
/// останавливаем устройство раньше, чем отпускаем объект).
private func systemTapIOProc(deviceID: AudioObjectID,
                             now: UnsafePointer<AudioTimeStamp>,
                             inputData: UnsafePointer<AudioBufferList>,
                             inputTime: UnsafePointer<AudioTimeStamp>,
                             outputData: UnsafeMutablePointer<AudioBufferList>,
                             outputTime: UnsafePointer<AudioTimeStamp>,
                             refcon: UnsafeMutableRawPointer?) -> OSStatus {
    guard let refcon else { return noErr }
    let recorder = Unmanaged<SystemTapRecorder>.fromOpaque(refcon).takeUnretainedValue()
    let hostTime = HostTime.nanos(machTime: UInt64(inputTime.pointee.mHostTime))
    recorder.handle(input: inputData, hostTime: hostTime)
    return noErr
}

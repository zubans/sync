package com.example.contactsync.cep

import android.content.Context
import android.os.Build
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyInfo
import android.security.keystore.KeyProperties
import android.security.keystore.StrongBoxUnavailableException
import android.system.Os
import android.util.AtomicFile
import java.io.File
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.PrivateKey
import java.security.Signature
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.util.UUID

/** Ключ создаётся в защищённом Keystore; экспортируется только публичная точка P-256. */
class Argon6DeviceKeys(private val context: Context) : cepcore.DeviceKeys {
    private val store: KeyStore = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
    private fun alias(id: String): String = "cep.argon6.${UUID.fromString(id)}"
    private fun file(id: String): AtomicFile = AtomicFile(File(context.noBackupFilesDir, "argon6-${UUID.fromString(id)}.json"))

    @Synchronized
    fun ensureKey(id: String) {
        val name = alias(id)
        if (!store.containsAlias(name)) {
            fun generate(strongBox: Boolean) {
                val spec = KeyGenParameterSpec.Builder(name, KeyProperties.PURPOSE_SIGN)
                    .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
                    .setDigests(KeyProperties.DIGEST_NONE)
                    .setUserAuthenticationRequired(false)
                if (Build.VERSION.SDK_INT >= 28) spec.setIsStrongBoxBacked(strongBox)
                KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, "AndroidKeyStore").apply {
                    initialize(spec.build())
                }.generateKeyPair()
            }
            if (Build.VERSION.SDK_INT >= 28 && context.packageManager.hasSystemFeature("android.hardware.strongbox_keystore")) {
                try { generate(true) } catch (_: StrongBoxUnavailableException) { generate(false) }
            } else generate(false)
        }
        privateKey(id)
    }

    private fun privateKey(id: String): PrivateKey {
        val key = store.getKey(alias(id), null) as? PrivateKey ?: error("Ключ v6 отсутствует: зарегистрируйте устройство")
        val info = KeyFactory.getInstance(key.algorithm, "AndroidKeyStore").getKeySpec(key, KeyInfo::class.java)
        val hardware = if (Build.VERSION.SDK_INT >= 31) {
            info.securityLevel == KeyProperties.SECURITY_LEVEL_STRONGBOX || info.securityLevel == KeyProperties.SECURITY_LEVEL_TRUSTED_ENVIRONMENT
        } else {
            @Suppress("DEPRECATION")
            info.isInsideSecureHardware
        }
        check(hardware && key.encoded == null) { "Для v6 требуется аппаратный неизвлекаемый ключ" }
        return key
    }

    @Synchronized
    override fun publicKey(keyID: String): ByteArray {
        privateKey(keyID)
        val public = store.getCertificate(alias(keyID)).publicKey as ECPublicKey
        fun coordinate(value: java.math.BigInteger): ByteArray {
            val bytes = value.toByteArray()
            return bytes.takeLast(32).toByteArray().let { ByteArray(32 - it.size) + it }
        }
        return byteArrayOf(4) + coordinate(public.w.affineX) + coordinate(public.w.affineY)
    }

    @Synchronized
    override fun signDigest(keyID: String, digest: ByteArray): ByteArray {
        require(digest.size == 32) { "Ожидается SHA-256 digest" }
        return Signature.getInstance("NONEwithECDSA").run {
            initSign(privateKey(keyID)); update(digest); sign()
        }
    }

    @Synchronized
    override fun loadState(keyID: String): ByteArray = try {
        file(keyID).openRead().use { input ->
            val data = input.readBytes()
            require(data.size <= 262144) { "Состояние v6 слишком велико" }
            data
        }
    } catch (_: java.io.FileNotFoundException) { byteArrayOf() }

    @Synchronized
    override fun saveState(keyID: String, state: ByteArray) {
        require(state.size <= 262144)
        val target = file(keyID)
        val output = target.startWrite()
        try {
            Os.fchmod(output.fd, 384)
            output.write(state)
            target.finishWrite(output)
        } catch (error: Exception) {
            target.failWrite(output)
            throw error
        }
    }
}

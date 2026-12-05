package com.example.contactsync.cep

import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.material3.Button
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.platform.LocalContext
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/** Регистрация переносит публичный запрос/ответ; приватный ключ никогда не передаётся оператору. */
@Composable
fun Argon6Enrollment(profileID: String) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val keys = remember { Argon6DeviceKeys(context) }
    var request by remember(profileID) { mutableStateOf<String?>(null) }
    var status by remember(profileID) { mutableStateOf("") }
    var busy by remember(profileID) { mutableStateOf(false) }
    val export = rememberLauncherForActivityResult(ActivityResultContracts.CreateDocument("application/json")) { uri ->
        if (uri != null && request != null) scope.launch {
            runCatching { withContext(Dispatchers.IO) { context.contentResolver.openOutputStream(uri)?.use { it.write(request!!.toByteArray()) } ?: error("Не удалось записать запрос") } }
                .onSuccess { status = "Передайте публичный запрос оператору CA; затем импортируйте ответ" }
                .onFailure { status = it.message ?: "Ошибка экспорта" }
        }
    }
    val bundle = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri ->
        if (uri != null) scope.launch {
            busy = true
            runCatching { withContext(Dispatchers.IO) {
                val raw = context.contentResolver.openInputStream(uri)?.use { input -> input.readBytes().also { require(it.size <= 262144) }.decodeToString() } ?: error("Не удалось прочитать bundle")
                keys.ensureKey(profileID)
                cepcore.Cepcore.createDeviceRequest(raw, profileID, keys)
            } }.onSuccess { request = it; status = "Запрос готов к сохранению" }.onFailure { status = it.message ?: "Ошибка регистрации" }
            busy = false
        }
    }
    val certificate = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri ->
        if (uri != null) scope.launch {
            busy = true
            runCatching { withContext(Dispatchers.IO) {
                val raw = context.contentResolver.openInputStream(uri)?.use { input -> input.readBytes().also { require(it.size <= 262144) }.decodeToString() } ?: error("Не удалось прочитать ответ")
                cepcore.Cepcore.importDeviceState(raw, profileID, keys)
            } }.onSuccess { status = "Сертификат проверен и установлен" }.onFailure { status = it.message ?: "Ошибка импорта" }
            busy = false
        }
    }
    Text("Ключ v6 создаётся в StrongBox или аппаратном Keystore. Bundle должен быть получен от доверенного оператора.")
    Button(enabled = !busy && !CepEngine.state.value.isActive, onClick = { bundle.launch(arrayOf("application/json", "application/octet-stream")) }) { Text("1. Выбрать bundle и создать запрос") }
    Button(enabled = request != null && !busy, onClick = { export.launch("argon6-request.json") }) { Text("2. Сохранить публичный запрос") }
    Button(enabled = !busy && !CepEngine.state.value.isActive, onClick = { certificate.launch(arrayOf("application/json", "application/octet-stream")) }) { Text("3. Импортировать ответ CA") }
    if (status.isNotEmpty()) Text(status)
}

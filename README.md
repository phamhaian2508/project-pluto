# Pluto

Blockchain thử nghiệm viết bằng Go, sử dụng CometBFT, EVM của go-ethereum và PebbleDB. Chạy các lệnh dưới đây từ thư mục gốc dự án bằng PowerShell; mỗi lần chỉ chọn một cấu hình cho cùng thư mục dữ liệu.

## 1. Báo cáo đồ án

- [Báo cáo đồ án tốt nghiệp](<docs/Trịnh Huy Cường- Phạm Hải An- Nguyễn Anh Tuấn- Báo cáo ĐATN.pdf>)
- [Đề cương đồ án](<docs/Trịnh Huy Cường- Phạm Hải An- Nguyễn Anh Tuấn- Đề cương ĐATN.pdf>)
- [Bản thảo bài báo về thực thi EVM song song](docs/Pluto_Parallel_EVM_Execution_Manuscript.pdf)

## 2. Chạy một node

### Các chế độ thực thi

```powershell
go run ./cmd/plutod --home .\.pluto-home --executor=sequential
go run ./cmd/plutod --home .\.pluto-home --executor=occ --workers=auto
go run ./cmd/plutod --home .\.pluto-home --executor=grouped --workers=auto
go run ./cmd/plutod --home .\.pluto-home --executor=predicted-occ --workers=auto
```

### Checkpoint cho một node

```powershell
go run ./cmd/plutod --home .\.pluto-home --executor=occ --workers=auto --checkpoint=off
go run ./cmd/plutod --home .\.pluto-home --executor=occ --workers=auto --checkpoint=fixed --checkpoint-interval=100
go run ./cmd/plutod --home .\.pluto-home --executor=occ --workers=auto --checkpoint=history
go run ./cmd/plutod --home .\.pluto-home --executor=predicted-occ --workers=auto --checkpoint=adaptive --checkpoint-model .\results\phase3\model.json
```

## 3. Chạy mạng bốn validator

Tạo mạng khi chưa có thư mục dữ liệu:

```powershell
.\scripts\setup-pluto-network.ps1 -Root ".\.pluto-network"
```

Chọn một cấu hình khởi động:

```powershell
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network" -Executor sequential -Workers 1
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network" -Executor occ -Workers auto
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network" -Executor grouped -Workers auto
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network" -Executor predicted-occ -Workers auto
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network" -Executor occ -Workers auto -Checkpoint history
```

Theo dõi, dừng mạng hoặc khởi động lại riêng validator1 với OCC/history:

```powershell
.\scripts\pluto-network-dashboard.ps1 -Root ".\.pluto-network"
.\scripts\stop-pluto-network.ps1 -Root ".\.pluto-network"
.\scripts\stop-pluto-network.ps1 -Root ".\.pluto-network" -Node validator1
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network" -Node validator1 -Executor occ -Workers auto -Checkpoint history
```

## 4. Chạy cấu hình hỗn hợp

Dùng root riêng; nếu chưa có mạng mixed, tạo bằng `setup-pluto-network.ps1 -Root ".\.pluto-network-mixed" -PortOffset 100`.

```powershell
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network-mixed" -Node validator1 -Executor sequential -Workers 1 -Checkpoint off
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network-mixed" -Node validator2 -Executor occ -Workers auto -Checkpoint fixed -CheckpointInterval 100
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network-mixed" -Node validator3 -Executor occ -Workers auto -Checkpoint history
.\scripts\start-pluto-network.ps1 -Root ".\.pluto-network-mixed" -Node validator4 -Executor occ -Workers auto -Checkpoint adaptive -CheckpointModel ".\.pluto-network-mixed\model.json"
.\scripts\pluto-network-dashboard.ps1 -Root ".\.pluto-network-mixed"
.\scripts\stop-pluto-network.ps1 -Root ".\.pluto-network-mixed"
```

Chính sách `adaptive` yêu cầu model đã được hiệu chuẩn và đặt đúng đường dẫn trước khi khởi động.

## 5. Gửi PLU và kiểm tra số dư

Chọn RPC trong chính phiên PowerShell đang dùng. Các cổng dưới đây áp dụng cho cấu hình mẫu; mạng đã tùy chỉnh cần đọc địa chỉ trong `network.json`.

```powershell
# Một node
$env:PLUTO_ETH_RPC_URL = "http://127.0.0.1:8545"
$env:PLUTO_COMET_RPC_URL = "http://127.0.0.1:26657"

# Hoặc mạng bốn validator
$env:PLUTO_ETH_RPC_URL = "http://127.0.0.1:18545"
$env:PLUTO_COMET_RPC_URL = "http://127.0.0.1:27757"

# Hoặc mạng mixed tạo với PortOffset 100
$env:PLUTO_ETH_RPC_URL = "http://127.0.0.1:18645"
$env:PLUTO_COMET_RPC_URL = "http://127.0.0.1:27857"
```

Với mạng bốn validator, đọc tài khoản được cấp tiền từ file cục bộ. Đổi đường dẫn sang `.pluto-network-mixed` nếu dùng mạng mixed.

```powershell
$accounts = Get-Content ".\.pluto-network\accounts.json" -Raw | ConvertFrom-Json
$env:PLUTO_TEST_KEY = $accounts[0].private_key
go run ./cmd/plutotx balance $accounts[0].address
$recipient = Read-Host "Nhap dia chi vi nhan (0x...)"
go run ./cmd/plutotx send -key $env:PLUTO_TEST_KEY -to $recipient -plu 1
```

Với node đơn, dùng khóa của tài khoản có tiền trên chính mạng đó. Không ghi khóa vào tài liệu hoặc commit `accounts.json`.

## 6. So sánh executor và tải mạng

```powershell
# So sánh hai mạng bốn validator riêng biệt
.\scripts\compare-executors.ps1 -Transactions 50 -Samples 5

# So sánh trực tiếp trong harness
go test ./test/harness -run '^TestSequentialParallelPerformanceReport$' -count=1 -v
go test ./test/harness -run '^TestContractContentionSequentialParallelReport$' -count=1 -v
go test ./test/harness -run '^TestIncorrectAccessListContractContentionSequentialParallelReport$' -count=1 -v
go test ./test/harness -run '^TestSameContractDisjointAccessListSequentialParallelReport$' -count=1 -v
go test ./test/harness -run '^$' -bench '^BenchmarkSequentialVsParallelIndependentTransfers$' -benchmem -count=1
```

Các report đo `ExecuteBlock`, không phải TPS đầu cuối của mạng. Report chuyển coin dùng đường Parallel mặc định; benchmark `BenchmarkSequentialVsParallelIndependentTransfers` bật OCC SlidingWindow. Xem thêm [hướng dẫn harness](test/harness/README.md).

## 7. Kiểm thử và công cụ pluto-lab

```powershell
go test ./... -count=1
go test ./test/harness -run '^TestAllExecutionModesMatchSequentialAndGeth$' -count=1 -v
go test ./test/harness -count=1 -v
go test ./internal/plutonetwork -count=1 -v

# Đối chiếu fixture
go run ./cmd/pluto-lab verify --suite phase1 --case all --mode all --checkpoint off
go run ./cmd/pluto-lab verify --suite phase2 --case all --mode occ --checkpoint all --workers 4

# Hiệu chuẩn trước khi dùng checkpoint thích ứng
go run ./cmd/pluto-lab calibrate --suite phase3 --out .\results\phase3\model.json
go run ./cmd/pluto-lab verify --suite phase3 --case all --mode occ --checkpoint adaptive --model .\results\phase3\model.json --workers 4

# So sánh chính sách checkpoint
go run ./cmd/pluto-lab bench --suite phase3 --mode occ --workers 4 --checkpoint all --model .\results\phase3\model.json --runs 10 --gomaxprocs 4 --evm-bin "$env:USERPROFILE\go\bin\evm.exe" --out .\results\phase3-checkpoint-comparison
```

Các phép đối chiếu cần Geth `evm t8n` yêu cầu binary tương thích trong `PATH`, qua `EVM_BIN` hoặc `--evm-bin`. Đường dẫn trong ví dụ benchmark cần trỏ tới binary thực tế trên máy.

DB, khóa node, tài khoản cục bộ, binary và thư mục `results` được giữ ngoài Git. Dừng node trước khi thay đổi dữ liệu mạng; dùng `-Rebuild` khi cần dựng lại binary do script quản lý.

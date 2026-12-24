package builtin

// Doc is a short usage/documentation entry shown by the language server and
// the CLI. Signature is language-neutral; EN/ZH are the descriptions.
type Doc struct {
	Signature string
	EN        string
	ZH        string
}

// Docs documents the built-in functions.
var Docs = map[string]Doc{
	"yield": {"yield()", "Pause until the next game tick.", "暂停到下一个游戏 tick。"},
	"sleep": {"sleep(sec)", "Pause for sec seconds.", "暂停 sec 秒。"},
	"hcf":   {"hcf()", "Halt and catch fire (destroys the chip).", "停机并起火（会炸毁芯片）。"},

	"abs":   {"abs(x)", "Absolute value.", "绝对值。"},
	"sgn":   {"sgn(x)", "Sign of x: -1, 0 or 1.", "x 的符号：-1、0 或 1。"},
	"sqrt":  {"sqrt(x)", "Square root.", "平方根。"},
	"exp":   {"exp(x)", "e raised to x.", "e 的 x 次幂。"},
	"log":   {"log(x)", "Natural logarithm.", "自然对数。"},
	"floor": {"floor(x)", "Round down.", "向下取整。"},
	"ceil":  {"ceil(x)", "Round up.", "向上取整。"},
	"round": {"round(x)", "Round to nearest.", "四舍五入。"},
	"trunc": {"trunc(x)", "Drop the fractional part.", "去掉小数部分。"},
	"rand":  {"rand()", "Random value in [0, 1).", "[0, 1) 的随机值。"},
	"sin":   {"sin(x)", "Sine (radians).", "正弦（弧度）。"},
	"cos":   {"cos(x)", "Cosine (radians).", "余弦（弧度）。"},
	"tan":   {"tan(x)", "Tangent (radians).", "正切（弧度）。"},
	"asin":  {"asin(x)", "Arc sine.", "反正弦。"},
	"acos":  {"acos(x)", "Arc cosine.", "反余弦。"},
	"atan":  {"atan(x)", "Arc tangent.", "反正切。"},
	"atan2": {"atan2(y, x)", "Arc tangent of y/x using signs.", "按 y/x 的符号求反正切。"},
	"isNaN": {"isNaN(x)", "1 if x is NaN else 0.", "x 是 NaN 时为 1，否则 0。"},

	"hash": {"hash(\"...\")", "Compile-time CRC-32 of a string (IC10 HASH).", "编译期计算字符串的 CRC-32（IC10 HASH）。"},
	"len":  {"len(table)", "Compile-time element count of a top-level data table.", "顶层 data 表的编译期元素个数。"},
	"str":  {"str(\"...\")", "Display-string operand (IC10 STR).", "显示字符串操作数（IC10 STR）。"},
	"raw":  {"raw(\"...\")", "Emit the argument verbatim as an IC10 operand.", "把参数原样作为 IC10 操作数输出。"},

	"pi":      {"pi", "Math constant π (game constant).", "数学常量 π（游戏常量）。"},
	"deg2rad": {"deg2rad", "Degrees → radians constant (game constant).", "角度转弧度常量（游戏常量）。"},
	"rad2deg": {"rad2deg", "Radians → degrees constant (game constant).", "弧度转角度常量（游戏常量）。"},
	"epsilon": {"epsilon", "Machine epsilon (smallest double, game constant).", "机器 epsilon（最小双精度值，游戏常量）。"},

	"pow": {"pow(a, b)", "a to the power b.", "a 的 b 次幂。"},
	"min": {"min(a, b)", "Smaller of a and b.", "a、b 中较小者。"},
	"max": {"max(a, b)", "Larger of a and b.", "a、b 中较大者。"},
	"sla": {"sla(a, b)", "Arithmetic left shift.", "算术左移。"},
	"srl": {"srl(a, b)", "Logical right shift.", "逻辑右移。"},
	"rol": {"rol(a, b)", "Rotate left.", "循环左移。"},
	"ror": {"ror(a, b)", "Rotate right.", "循环右移。"},

	"ext": {"ext(source, offset, length)", "Extract a bit field.", "提取位域。"},
	"ins": {"ins(field, offset, length)", "Insert a bit field.", "插入位域。"},

	"clamp": {"clamp(x, lo, hi)", "Clamp x to [lo, hi].", "把 x 限制在 [lo, hi]。"},
	"lerp":  {"lerp(a, b, t)", "Linear interpolation from a to b by t.", "按 t 在 a、b 间线性插值。"},

	"push": {"push(x)", "Push x onto the stack.", "把 x 压入栈。"},
	"pop":  {"pop()", "Pop the top of the stack.", "弹出栈顶。"},
	"peek": {"peek()", "Read the top of the stack.", "读取栈顶（不弹出）。"},
	"poke": {"poke(addr, v)", "Write v to stack address addr.", "把 v 写到栈地址 addr。"},

	"approx":        {"approx(a, b, tol)", "1 if a ≈ b within tol.", "在容差 tol 内 a ≈ b 时为 1。"},
	"approxZero":    {"approxZero(a, tol)", "1 if a ≈ 0 within tol.", "在容差 tol 内 a ≈ 0 时为 1。"},
	"notApprox":     {"notApprox(a, b, tol)", "1 if a is not ≈ b within tol (IC10 sna).", "在容差 tol 内 a 不≈ b 时为 1（IC10 sna）。"},
	"notApproxZero": {"notApproxZero(a, tol)", "1 if a is not ≈ 0 within tol (IC10 snaz).", "在容差 tol 内 a 不≈ 0 时为 1（IC10 snaz）。"},
	"isNotNaN":      {"isNotNaN(x)", "1 if x is not NaN (IC10 snanz).", "x 不是 NaN 时为 1（IC10 snanz）。"},

	"isSet":   {"isSet(dev)", "1 if the device is connected.", "设备已连接时为 1。"},
	"isUnset": {"isUnset(dev)", "1 if the device is not connected.", "设备未连接时为 1。"},
	"rmap":    {"rmap(dev, hash)", "Map a reagent hash to the prefab the device needs.", "把反应物 hash 映射为设备所需的 prefab。"},
	"get":     {"get(dev, addr)", "Read a device memory address (dev = port, id or register).", "读取设备内存地址（dev 可为端口、id 或寄存器）。"},
	"put":     {"put(dev, addr, v)", "Write a device memory address (dev = port, id or register).", "写入设备内存地址（dev 可为端口、id 或寄存器）。"},
	"clr":     {"clr(dev)", "Clear a device.", "清空设备。"},
	"clrById": {"clrById(id)", "Clear a device addressed by id (IC10 clrd).", "按设备 id 清空设备（IC10 clrd）。"},
	"getd":    {"getd(id, addr)", "Read a device address by id (emits unified get).", "按设备 id 读取地址（生成统一 get）。"},
	"putd":    {"putd(id, addr, v)", "Write a device address by id (emits unified put).", "按设备 id 写入地址（生成统一 put）。"},

	"readReagent":     {"readReagent(dev, mode, key)", "Read a device reagent (IC10 lr).", "读取设备反应物（IC10 lr）。"},
	"readReagentById": {"readReagentById(id, mode, key)", "Read a device reagent from a device addressed by ReferenceId (IC10 lr rN).", "按设备 ReferenceId 读取反应物（IC10 lr rN）。"},
	"logicalNor":      {"logicalNor(a, b)", "Bitwise NOR (IC10 nor).", "按位或非（IC10 nor）。"},

	"read":          {"read(dev, lt)", "Read a device logic type chosen at runtime.", "读取运行期决定的 logic type。"},
	"write":         {"write(dev, lt, v)", "Write a device logic type chosen at runtime.", "写入运行期决定的 logic type。"},
	"readById":      {"readById(id, lt)", "Read a logic type from a device by ReferenceId (IC10 l with a ReferenceId operand).", "按 ReferenceId 读取 logic type（IC10 l，ReferenceId 作设备操作数）。"},
	"writeById":     {"writeById(id, lt, v)", "Write a logic type to a device by ReferenceId (IC10 s with a ReferenceId operand).", "按 ReferenceId 写入 logic type（IC10 s，ReferenceId 作设备操作数）。"},
	"readDev":       {"readDev(reg, lt)", "Read a logic type from a runtime-selected device port (IC10 l with drN).", "从运行期选择的设备端口读取 logic type（IC10 l + drN）。"},
	"writeDev":      {"writeDev(reg, lt, v)", "Write a logic type to a runtime-selected device port (IC10 s with drN).", "向运行期选择的设备端口写入 logic type（IC10 s + drN）。"},
	"readByIdSlot":  {"readByIdSlot(id, index, slt)", "Read a slot property from a device by ReferenceId (IC10 ls rN).", "按 ReferenceId 读取槽位属性（IC10 ls rN）。"},
	"writeByIdSlot": {"writeByIdSlot(id, index, slt, v)", "Write a slot property to a device by ReferenceId (IC10 ss rN).", "按 ReferenceId 写入槽位属性（IC10 ss rN）。"},
	"readDevSlot":   {"readDevSlot(reg, index, slt)", "Read a slot property from a runtime-selected device port (IC10 ls drN).", "从运行期选择的设备端口读取槽位属性（IC10 ls drN）。"},
	"writeDevSlot":  {"writeDevSlot(reg, index, slt, v)", "Write a slot property to a runtime-selected device port (IC10 ss drN).", "向运行期选择的设备端口写入槽位属性（IC10 ss drN）。"},
	"isLoadValid":   {"isLoadValid(dev, \"lt\")", "Condition: device supports reading lt.", "条件：设备支持读取该 logic type。"},
	"isStoreValid":  {"isStoreValid(dev, \"lt\")", "Condition: device supports writing lt.", "条件：设备支持写入该 logic type。"},
}

// BatchDocs documents the batch.* methods (keyed by method name).
var BatchDocs = map[string]Doc{
	"read":     {"batch.read(typeHash, logic, mode)", "Aggregate a logic type over devices of one type.", "对同类型设备聚合读取一个 logic type。"},
	"readName": {"batch.readName(typeHash, nameHash, logic, mode)", "Aggregate over devices matching a name hash.", "按名字 hash 筛选后聚合读取。"},
	"readSlot": {"batch.readSlot(typeHash, slot, logic, mode)", "Aggregate a slot property.", "聚合读取槽位属性。"},
	"readNameSlot": {"batch.readNameSlot(typeHash, nameHash, slot, logic, mode)",
		"Aggregate a slot property by name hash.", "按名字 hash + 槽位聚合读取。"},
	"write":     {"batch.write(typeHash, logic, value)", "Write a logic type to all devices of one type.", "对所有同类型设备写入一个 logic type。"},
	"writeName": {"batch.writeName(typeHash, nameHash, logic, value)", "Write to devices matching a name hash.", "按名字 hash 筛选后写入。"},
	"writeSlot": {"batch.writeSlot(typeHash, slot, logic, value)", "Write a slot property.", "写入槽位属性。"},
}

// SorterDocs documents the sorter.* stack-instruction builders (keyed by
// method name).
var SorterDocs = map[string]Doc{
	"filterPrefabHash":          {"sorter.filterPrefabHash(hash)", "FilterPrefabHashEquals instruction.", "FilterPrefabHashEquals 指令。"},
	"filterPrefabHashNotEquals": {"sorter.filterPrefabHashNotEquals(hash)", "FilterPrefabHashNotEquals instruction.", "FilterPrefabHashNotEquals 指令。"},
	"filterSortingClass":        {"sorter.filterSortingClass(op, class)", "FilterSortingClassCompare instruction.", "FilterSortingClassCompare 指令。"},
	"filterSlotType":            {"sorter.filterSlotType(op, slotClass)", "FilterSlotTypeCompare instruction.", "FilterSlotTypeCompare 指令。"},
	"filterQuantity":            {"sorter.filterQuantity(op, quantity)", "FilterQuantityCompare instruction.", "FilterQuantityCompare 指令。"},
	"limitNextExecutionByCount": {"sorter.limitNextExecutionByCount(count)", "LimitNextExecutionByCount instruction.", "LimitNextExecutionByCount 指令。"},
}

// PrinterDocs documents the printer.* stack-instruction builders (keyed by
// method name).
var PrinterDocs = map[string]Doc{
	"none":                 {"printer.none()", "No-op instruction (OP 0).", "空操作指令（OP 0）。"},
	"stackPointer":         {"printer.stackPointer(index)", "StackPointer instruction (OP 1, stack address 63).", "StackPointer 指令（OP 1，仅栈地址 63）。"},
	"executeRecipe":        {"printer.executeRecipe(quantity, prefabHash)", "ExecuteRecipe instruction (OP 2, stack addresses 0..53).", "ExecuteRecipe 指令（OP 2，栈地址 0..53）。"},
	"waitUntilNextValid":   {"printer.waitUntilNextValid()", "WaitUntilNextValid instruction (OP 3).", "WaitUntilNextValid 指令（OP 3）。"},
	"jumpIfNextInvalid":    {"printer.jumpIfNextInvalid(stackAddress)", "JumpIfNextInvalid instruction (OP 4).", "JumpIfNextInvalid 指令（OP 4）。"},
	"jumpToAddress":        {"printer.jumpToAddress(stackAddress)", "JumpToAddress instruction (OP 5).", "JumpToAddress 指令（OP 5）。"},
	"deviceSetLock":        {"printer.deviceSetLock(lockState)", "DeviceSetLock instruction (OP 6).", "DeviceSetLock 指令（OP 6）。"},
	"ejectReagent":         {"printer.ejectReagent(reagentHash)", "EjectReagent instruction (OP 7).", "EjectReagent 指令（OP 7）。"},
	"ejectAllReagents":     {"printer.ejectAllReagents()", "EjectAllReagents instruction (OP 8).", "EjectAllReagents 指令（OP 8）。"},
	"missingRecipeReagent": {"printer.missingRecipeReagent(quantityCeil, reagentHash)", "MissingRecipeReagent instruction (OP 9, stack addresses 54..62).", "MissingRecipeReagent 指令（OP 9，栈地址 54..62）。"},
}

// LogicTypeDocs documents the most common device logic types.
var LogicTypeDocs = map[string]Doc{
	"On":                {"On", "Device on/off (1/0).", "设备开关（1/0）。"},
	"Open":              {"Open", "Open/closed (1/0).", "开/关（1/0）。"},
	"Mode":              {"Mode", "Operating mode.", "运行模式。"},
	"Setting":           {"Setting", "Generic set point.", "通用设定值。"},
	"Activate":          {"Activate", "Device active (1/0).", "设备激活（1/0）。"},
	"Lock":              {"Lock", "Locked (1/0).", "锁定（1/0）。"},
	"Temperature":       {"Temperature", "Temperature in Kelvin.", "温度（开尔文）。"},
	"Pressure":          {"Pressure", "Pressure in kPa.", "压力（kPa）。"},
	"PressureExternal":  {"PressureExternal", "External pressure.", "外部压力。"},
	"PressureInternal":  {"PressureInternal", "Internal pressure.", "内部压力。"},
	"PressureOutput":    {"PressureOutput", "Output-side pressure.", "出口压力。"},
	"PressureInput":     {"PressureInput", "Input-side pressure.", "入口压力。"},
	"Ratio":             {"Ratio", "A 0..1 ratio.", "0..1 的比例。"},
	"Charge":            {"Charge", "Stored energy.", "存储的电量。"},
	"Error":             {"Error", "Error state (1/0).", "错误状态（1/0）。"},
	"Filtration":        {"Filtration", "Filtration on/off.", "过滤开关。"},
	"AirRelease":        {"AirRelease", "Release air.", "释放空气。"},
	"Rpm":               {"Rpm", "Rotational speed.", "转速。"},
	"Stress":            {"Stress", "Mechanical stress.", "机械应力。"},
	"Throttle":          {"Throttle", "Throttle 0..100.", "节流 0..100。"},
	"CombustionLimiter": {"CombustionLimiter", "Combustion limiter.", "燃烧限制。"},
	"ExportCount":       {"ExportCount", "Items exported since last clear.", "自上次清零以来的导出数量。"},
	"Occupied":          {"Occupied", "Slot occupied (1/0).", "槽位是否占用（1/0）。"},
	"Quantity":          {"Quantity", "Stack quantity.", "堆叠数量。"},
	"Mature":            {"Mature", "Plant matured (1/0).", "植物成熟（1/0）。"},
	"Harvest":           {"Harvest", "Harvest a plant (write 1).", "收获植物（写 1）。"},
	"Damage":            {"Damage", "Damage level.", "损坏程度。"},
	"PositionX":         {"PositionX", "World X coordinate.", "世界坐标 X。"},
	"PositionY":         {"PositionY", "World Y coordinate.", "世界坐标 Y。"},
	"PositionZ":         {"PositionZ", "World Z coordinate.", "世界坐标 Z。"},
	"Horizontal":        {"Horizontal", "Horizontal angle.", "水平角度。"},
	"Vertical":          {"Vertical", "Vertical angle.", "垂直角度。"},
	"NameHash":          {"NameHash", "Device name hash.", "设备名称 hash。"},
	"PrefabHash":        {"PrefabHash", "Prefab (structure) hash.", "预制体（结构）hash。"},
	"SortingClass":      {"SortingClass", "Sorting class of the slot contents.", "槽内物品的分类类别。"},
	"FreeSlots":         {"FreeSlots", "Number of free slots.", "空闲槽位数量。"},
	"TotalSlots":        {"TotalSlots", "Total number of slots.", "槽位总数。"},
}

// EnumDocs documents enum receivers used as `Receiver.Member` constants.
var EnumDocs = map[string]Doc{
	"Color":              {"Color", "Device color (LogicType.Color).", "设备颜色（LogicType.Color）。"},
	"PowerMode":          {"PowerMode", "Area Power Controller charge state.", "区域电源控制器充电状态。"},
	"DisplayMode":        {"DisplayMode", "LED display readout mode.", "LED 显示器读数模式。"},
	"Sound":              {"Sound", "Speaker / klaxon alert (game enum SoundAlert).", "扬声器/警报音效（游戏枚举 SoundAlert）。"},
	"SorterInstruction":  {"SorterInstruction", "Logic sorter filter instruction.", "逻辑分类器过滤指令。"},
	"SlotClass":          {"SlotClass", "Slot class.", "槽位类别。"},
	"SortingClass":       {"SortingClass", "Item sorting class.", "物品分类类别。"},
	"ReagentMode":        {"ReagentMode", "Reagent query mode.", "反应物查询模式。"},
	"PrinterInstruction": {"PrinterInstruction", "Printer instruction.", "打印机指令。"},
}

// EnumMemberDocs documents individual enum members (keyed "Receiver.Member").
var EnumMemberDocs = map[string]Doc{
	"Color.Blue":   {"Color.Blue", "Blue", "蓝色"},
	"Color.Gray":   {"Color.Gray", "Gray", "灰色"},
	"Color.Green":  {"Color.Green", "Green", "绿色"},
	"Color.Orange": {"Color.Orange", "Orange", "橙色"},
	"Color.Red":    {"Color.Red", "Red", "红色"},
	"Color.Yellow": {"Color.Yellow", "Yellow", "黄色"},
	"Color.White":  {"Color.White", "White", "白色"},
	"Color.Black":  {"Color.Black", "Black", "黑色"},
	"Color.Brown":  {"Color.Brown", "Brown", "棕色"},
	"Color.Khaki":  {"Color.Khaki", "Khaki", "卡其"},
	"Color.Pink":   {"Color.Pink", "Pink", "粉色"},
	"Color.Purple": {"Color.Purple", "Purple", "紫色"},

	"PowerMode.Idle":        {"PowerMode.Idle", "Idle", "空闲"},
	"PowerMode.Discharged":  {"PowerMode.Discharged", "Discharged", "已放完"},
	"PowerMode.Discharging": {"PowerMode.Discharging", "Discharging", "放电中"},
	"PowerMode.Charging":    {"PowerMode.Charging", "Charging", "充电中"},
	"PowerMode.Charged":     {"PowerMode.Charged", "Charged", "已充满"},

	"DisplayMode.Default":    {"DisplayMode.Default", "Default", "默认"},
	"DisplayMode.Percent":    {"DisplayMode.Percent", "Percent", "百分比"},
	"DisplayMode.Power":      {"DisplayMode.Power", "Power", "功率"},
	"DisplayMode.Kelvin":     {"DisplayMode.Kelvin", "Kelvin", "开尔文"},
	"DisplayMode.Celsius":    {"DisplayMode.Celsius", "Celsius", "摄氏度"},
	"DisplayMode.Meters":     {"DisplayMode.Meters", "Meters", "米"},
	"DisplayMode.Credits":    {"DisplayMode.Credits", "Credits", "信用点"},
	"DisplayMode.Seconds":    {"DisplayMode.Seconds", "Seconds", "秒"},
	"DisplayMode.Minutes":    {"DisplayMode.Minutes", "Minutes", "分钟"},
	"DisplayMode.Days":       {"DisplayMode.Days", "Days", "天"},
	"DisplayMode.String":     {"DisplayMode.String", "String (custom text)", "字符串（自定义文本）"},
	"DisplayMode.Fahrenheit": {"DisplayMode.Fahrenheit", "Fahrenheit", "华氏度"},
	"DisplayMode.Litres":     {"DisplayMode.Litres", "Litres", "升"},
	"DisplayMode.Mol":        {"DisplayMode.Mol", "Mol", "摩尔"},
	"DisplayMode.Pa":         {"DisplayMode.Pa", "Pascals", "帕斯卡"},
	"DisplayMode.Newtons":    {"DisplayMode.Newtons", "Newtons", "牛顿"},
	"DisplayMode.Degrees":    {"DisplayMode.Degrees", "Degrees", "角度"},
}

// KeywordDocs documents the language keywords and low-level control flow.
var KeywordDocs = map[string]Doc{
	"func":     {"func name(params) type { ... }", "Function; fully inlined, no recursion.", "函数；全内联，不支持递归。"},
	"const":    {"const Name = value", "Compile-time constant.", "编译期常量。"},
	"var":      {"var x = value", "Local variable.", "局部变量。"},
	"if":       {"if cond { ... }", "Conditional branch (optional init: `if x := expr; cond`).", "条件分支（可带初始化：`if x := expr; cond`）。"},
	"for":      {"for cond { ... }", "Loop (also `for i := range n` / `for i, v := range Table`).", "循环（也支持 `for i := range n` / `for i, v := range Table`）。"},
	"switch":   {"switch x { case 1: ... }", "Multi-way branch (cases may be intervals `case 1..5`; optional init).", "多分支（case 可为区间 `case 1..5`；可带初始化）。"},
	"return":   {"return expr", "Return from a function.", "从函数返回。"},
	"break":    {"break [Label]", "Leave the loop (optionally a labeled outer loop).", "跳出循环（可指定外层标签）。"},
	"continue": {"continue [Label]", "Next loop iteration (optionally a labeled outer loop).", "进入下一次循环（可指定外层标签）。"},
	"range":    {"for i := range n", "Iterate over a count or a `data` table.", "遍历计数或 `data` 表。"},
	"label":    {"label name:", "Jump target (low-level).", "跳转目标（底层）。"},
	"goto":     {"goto name", "Unconditional jump (low-level).", "无条件跳转（底层）。"},
	"call":     {"call name", "Call a label, saving the return address.", "调用标签并保存返回地址。"},
	"ret":      {"ret", "Return to the saved address.", "返回保存的地址。"},
	"batch":    {"batch.read / batch.write ...", "Batch IO: aggregate reads/writes over devices of one type.", "批量 IO：对同类型设备聚合读写。"},
}

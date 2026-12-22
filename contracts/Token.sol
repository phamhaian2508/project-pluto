// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

// Token tối giản có metadata để ví đọc, không cần tham số khi triển khai.
contract Token {
    string public constant name = "Pluto Token";
    string public constant symbol = "PTKN";
    uint8 public constant decimals = 18;

    mapping(address => uint256) public balanceOf; // Ô lưu trữ 0.
    uint256 public totalSupply;                   // Ô lưu trữ 1.

    event Transfer(address indexed from, address indexed to, uint256 value);

    constructor() {
        totalSupply = 1_000_000 ether;
        balanceOf[msg.sender] = totalSupply;
        emit Transfer(address(0), msg.sender, totalSupply);
    }

    function transfer(address to, uint256 v) external returns (bool) {
        require(balanceOf[msg.sender] >= v, "balance");
        balanceOf[msg.sender] -= v;
        balanceOf[to] += v;
        emit Transfer(msg.sender, to, v);
        return true;
    }
}
